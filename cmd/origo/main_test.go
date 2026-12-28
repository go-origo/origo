package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The test binary doubles as the app the fake build returns.
func TestMain(m *testing.M) {
	if os.Getenv("ORIGO_FAKE_APP") == "1" {
		fakeApp(os.Args[1:])
	}
	// The test binary doubles as origo itself, to run main and its exec of the app.
	if os.Getenv("ORIGO_TEST_MAIN") == "1" {
		os.Args = append([]string{"origo"}, os.Args[1:]...)
		main()
	}
	os.Exit(m.Run())
}

func fakeApp(args []string) {
	if len(args) == 0 {
		os.Exit(0)
	}
	switch args[0] {
	case "exit":
		n, _ := strconv.Atoi(args[1])
		os.Exit(n)
	case "cat":
		_, _ = io.Copy(os.Stdout, os.Stdin)
	case "manifest:dump":
		fmt.Println(`{"schemaVersion": 1, "revision": 1, "origo": "(devel)", "app": {}, "channels": ["http", "mcp"], "modules": [], "events": [],
			"commands": [{"id": "x", "at": "routes.go:7", "operationId": "createTodo", "bindings": {"mcp": {"address": "todo_create"}, "http": {"method": "POST", "address": "/todos"}}}]}`)
	case "openapi:dump":
		for i, a := range args {
			if a == "-o" {
				_ = os.WriteFile(args[i+1], []byte(`{"openapi": "3.1.0"}`), 0o600)
			}
		}
	case "deploy:check":
		if slices.Contains(args, "ready.env") {
			fmt.Println(`{"ok": true, "env": "production", "findings": [{"code": "deploy-uses", "severity": "info", "message": "mail: postmark"}]}`)
			os.Exit(0)
		}
		if slices.Contains(args, "--env-file") {
			fmt.Println(`{"ok": true, "env": "production", "findings": [{"code": "deploy-docs", "severity": "warning", "message": "the docs UI is enabled"}]}`)
			os.Exit(0)
		}
		fmt.Println(`{"ok": false, "env": "", "findings": [{"code": "deploy-config", "severity": "error", "message": "API_SECRET is missing"}]}`)
		os.Exit(1)
	case "pwd":
		wd, _ := os.Getwd()
		fmt.Println(wd)
	default:
		fmt.Println(strings.Join(args, "|"))
	}
	os.Exit(0)
}

type result struct {
	code           int
	stdout, stderr string
	builds         []string
}

func runFake(t *testing.T, stdin string, buildErr error, args ...string) result {
	t.Helper()
	t.Setenv("ORIGO_FAKE_APP", "1")
	var out, errOut bytes.Buffer
	var r result
	r.code = run(context.Background(), args, env{
		stdin: strings.NewReader(stdin), stdout: &out, stderr: &errOut,
		build: func(_ context.Context, dir, pkg string, _ io.Writer) (string, func(), error) {
			r.builds = append(r.builds, dir+" "+pkg)
			if buildErr != nil {
				return "", nil, buildErr
			}
			return os.Args[0], nil, nil
		},
		start: runChild,
	})
	r.stdout, r.stderr = out.String(), errOut.String()
	return r
}

func TestForwardsArgumentsAndStreams(t *testing.T) {
	r := runFake(t, "", nil, "route:show", "POST /todos", "--json")
	if r.code != 0 || r.stdout != "route:show|POST /todos|--json\n" {
		t.Fatalf("%+v", r)
	}
	if r = runFake(t, "typed input", nil, "cat"); r.stdout != "typed input" {
		t.Fatalf("stdin not forwarded: %+v", r)
	}
}

func TestExitStatus(t *testing.T) {
	for _, code := range []int{0, 1, 2, 7} {
		if r := runFake(t, "", nil, "exit", strconv.Itoa(code)); r.code != code {
			t.Errorf("exit %d: got %d", code, r.code)
		}
	}
}

func TestFlags(t *testing.T) {
	dir := t.TempDir()
	r := runFake(t, "", nil, "-C", dir, "-p=./cmd/app", "pwd")
	if r.code != 0 || len(r.builds) != 1 || r.builds[0] != dir+" ./cmd/app" {
		t.Fatalf("%+v", r)
	}
	want, _ := filepath.EvalSymlinks(dir)
	if got, _ := filepath.EvalSymlinks(strings.TrimSpace(r.stdout)); got != want {
		t.Fatalf("app ran in %q, want %q", got, want)
	}
	if r := runFake(t, "", nil, "-x", "about"); r.code != 2 || len(r.builds) != 0 {
		t.Fatalf("unknown flag: %+v", r)
	}
	if r := runFake(t, "", nil, "-C"); r.code != 2 {
		t.Fatalf("missing value: %+v", r)
	}
	if r := runFake(t, "", nil, "-p", "-toolexec=/bin/true", "about"); r.code != 2 || len(r.builds) != 0 {
		t.Fatalf("a package starting with '-' was built: %+v", r)
	}
}

func TestOwnCommands(t *testing.T) {
	for _, args := range [][]string{nil, {"help"}, {"--help"}, {"-C", ".", "-h"}} {
		if r := runFake(t, "", nil, args...); r.code != 0 || !strings.Contains(r.stdout, "usage: origo") || len(r.builds) != 0 {
			t.Errorf("%q: %+v", args, r)
		}
	}
	if r := runFake(t, "", nil, "version"); r.code != 0 || !strings.HasPrefix(r.stdout, "origo ") {
		t.Errorf("version: %+v", r)
	}
	for cmd, want := range map[string]string{
		"make:jbo":        "unknown generator make:jbo (did you mean make:job?)",
		"make:everything": "unknown generator make:everything: one of make:command, ",
	} {
		if r := runFake(t, "", nil, cmd); r.code != 2 || len(r.builds) != 0 || !strings.Contains(r.stderr, want) {
			t.Errorf("%s: %+v", cmd, r)
		}
	}
	if r := runFake(t, "", nil, "--"); r.code != 0 || len(r.builds) != 1 {
		t.Errorf("-- alone did not run the app: %+v", r)
	}
	if r := runFake(t, "", nil, "--", "help"); r.code != 0 || r.stdout != "help\n" {
		t.Errorf("-- help was not forwarded: %+v", r)
	}
}

func TestBuildFailure(t *testing.T) {
	r := runFake(t, "", errors.New("go build . in /x: exit status 1"), "about")
	if r.code != 1 || !strings.Contains(r.stderr, "go build") {
		t.Fatalf("%+v", r)
	}
}

// realAppEnv points the app binary to a temporary cache and keeps Go's own build and module caches.
func realAppEnv(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("builds an app")
	}
	// HOME moves below, and with it the default module cache: keep the real
	// one too, since a temporary directory cannot remove its read-only files.
	for _, name := range []string{"GOCACHE", "GOMODCACHE"} {
		value, err := exec.Command("go", "env", name).Output()
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(name, strings.TrimSpace(string(value)))
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LocalAppData", t.TempDir())
}

// TestRealApp builds testdata/app with the Go toolchain and runs it as a child.
func TestRealApp(t *testing.T) {
	realAppEnv(t)
	var out, errOut bytes.Buffer
	e := env{stdin: strings.NewReader(""), stdout: &out, stderr: &errOut, build: goBuild, start: runChild}
	if code := run(t.Context(), []string{"-p", "./testdata/app", "route:list"}, e); code != 0 || !strings.Contains(out.String(), "greet") {
		t.Fatalf("route:list: exit %d: %s%s", code, out.String(), errOut.String())
	}
	out.Reset()
	if code := run(t.Context(), []string{"-p", "./testdata/app", "greet", "--name", "Ada"}, e); code != 0 || !strings.Contains(out.String(), "hi Ada") {
		t.Fatalf("greet: exit %d: %s%s", code, out.String(), errOut.String())
	}
	if code := run(t.Context(), []string{"-p", "./testdata/app", "nope"}, e); code != 2 {
		t.Fatalf("unknown command: exit %d, want the app's 2", code)
	}
	errOut.Reset()
	if code := run(t.Context(), []string{"-p", "./testdata/missing", "about"}, e); code != 1 || !strings.Contains(errOut.String(), "go build") {
		t.Fatalf("missing package: exit %d: %s", code, errOut.String())
	}
}

// TestMainExecsApp runs main, which replaces the process with the app where it can.
func TestMainExecsApp(t *testing.T) {
	realAppEnv(t)
	for _, tc := range []struct {
		args     []string
		code     int
		contains string
	}{
		{[]string{"-p", "./testdata/app", "greet", "--name", "Ada"}, 0, "hi Ada"},
		{[]string{"-p", "./testdata/app", "nope"}, 2, "unknown command"},
	} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], tc.args...)
		cmd.Env = append(os.Environ(), "ORIGO_TEST_MAIN=1")
		out, err := cmd.CombinedOutput()
		code := 0
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if code != tc.code || !strings.Contains(string(out), tc.contains) {
			t.Fatalf("%q: exit %d: %s", tc.args, code, out)
		}
	}
}

// When the cached binary cannot be replaced, as while it runs on Windows, the new
// one runs from its own directory, which the cleanup removes.
func TestBuildWhenBinaryIsBusy(t *testing.T) {
	realAppEnv(t)
	bin, cleanup, err := goBuild(t.Context(), ".", "./testdata/app", io.Discard)
	if err != nil || cleanup != nil {
		t.Fatalf("first build: %v, cleanup %v", err, cleanup != nil)
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(bin, "busy"), 0o700); err != nil {
		t.Fatal(err)
	}
	other, cleanup, err := goBuild(t.Context(), ".", "./testdata/app", io.Discard)
	if err != nil || cleanup == nil || other == bin {
		t.Fatalf("busy build: %q, %v, cleanup %v", other, err, cleanup != nil)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal(err)
	}
	cleanup()
	if _, err := os.Stat(filepath.Dir(other)); !os.IsNotExist(err) {
		t.Fatalf("cleanup left %s: %v", filepath.Dir(other), err)
	}
}

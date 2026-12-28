package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/tsclient"
)

// within waits for ok, which processes that a busy machine starts slowly make true.
func within(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestClientTS(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "api.ts")
	for _, args := range [][]string{{"client:ts"}, {"client:ts", "--check"}, {"client:ts", "-o", "api.ts", "more"}} {
		if r := runFake(t, "", nil, args...); r.code != 2 || !strings.Contains(r.stderr, "usage: origo client:ts") || len(r.builds) != 0 {
			t.Errorf("%q: %+v", args, r)
		}
	}
	check := func(want int, message string) {
		t.Helper()
		r := runFake(t, "", nil, "-C", dir, "client:ts", "-o", "api.ts", "--check")
		if r.code != want || !strings.Contains(r.stderr, message) {
			t.Fatalf("--check: %+v", r)
		}
	}
	check(1, "api.ts is out of date: run origo client:ts -o api.ts")
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("--check wrote the file: %v", err)
	}
	if r := runFake(t, "", nil, "-C", dir, "client:ts", "-o", "api.ts"); r.code != 0 || r.stdout != "wrote "+file+"\n" {
		t.Fatalf("%+v", r)
	}
	src, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(src), `createTodo: (input, options)`) {
		t.Fatalf("%v\n%s", err, src)
	}
	check(0, "")

	// An up-to-date file is left alone, for the frontend's own watcher.
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	if r := runFake(t, "", nil, "-C", dir, "client:ts", "-o", file); r.code != 0 || !strings.Contains(r.stdout, "is up to date") {
		t.Fatalf("%+v", r)
	}
	if info, err := os.Stat(file); err != nil || !info.ModTime().Equal(old) {
		t.Fatalf("the file was written again: %v", err)
	}
	if err := os.WriteFile(file, append(src, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	check(1, "out of date")

	// Git may check the client out with CRLF.
	if err := os.WriteFile(file, bytes.ReplaceAll(src, []byte("\n"), []byte("\r\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	check(0, "")

	// Code written by hand stays, unless --force.
	if err := os.WriteFile(file, []byte("export const mine = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := runFake(t, "", nil, "-C", dir, "client:ts", "-o", "api.ts"); r.code != 1 || !strings.Contains(r.stderr, "--force") {
		t.Fatalf("%+v", r)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "export const mine = 1\n" {
		t.Fatalf("client:ts replaced code written by hand: %v\n%s", err, got)
	}
	if r := runFake(t, "", nil, "-C", dir, "client:ts", "-o", "api.ts", "--force"); r.code != 0 {
		t.Fatalf("--force: %+v", r)
	}
	check(0, "")

	// The first run may be before the frontend has the directory.
	if r := runFake(t, "", nil, "-C", dir, "client:ts", "-o", "web/src/api.ts"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "web", "src"))
	if err != nil || len(entries) != 1 || entries[0].Name() != "api.ts" {
		t.Fatalf("%v, %v", entries, err)
	}
}

func TestDevClient(t *testing.T) {
	t.Setenv("ORIGO_FAKE_APP", "1")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &devRig{changes: make(chan struct{})}
	e := r.env(t)
	fake := e.build
	e.build = func(ctx context.Context, dir, pkg string, stderr io.Writer) (string, func(), error) {
		_, cleanup, err := fake(ctx, dir, pkg, stderr)
		return os.Args[0], cleanup, err
	}
	ctx, cancel := context.WithCancel(t.Context())
	code := make(chan int, 1)
	go func() {
		code <- run(ctx, []string{"-C", dir, "dev", "--no-check", "--client=api.ts", "--", "serve"}, e)
	}()

	file := filepath.Join(dir, "api.ts")
	wrote := func(n int) func() bool {
		return func() bool { return strings.Count(r.stderr.String(), "wrote "+file) == n }
	}
	within(t, "the client of the first build", wrote(1))
	if err := os.WriteFile(file, []byte(tsclient.Mark+"\nold"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.change()
	within(t, "the client of the second build", wrote(2))
	if src, err := os.ReadFile(file); err != nil || !strings.Contains(string(src), "createTodo") {
		t.Fatalf("%v\n%s", err, src)
	}

	// A failed write is reported and does not stop the app.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(file, 0o700); err != nil {
		t.Fatal(err)
	}
	r.change()
	within(t, "the error", func() bool { return strings.Contains(r.stderr.String(), file+" is not up to date: ") })
	if left, _ := filepath.Glob(filepath.Join(dir, ".origo-client-*")); len(left) > 0 {
		t.Errorf("temporary files are left: %q", left)
	}
	cancel()
	if c := <-code; c != 0 {
		t.Fatalf("exit %d", c)
	}
}

// TestClientTSTodoapp calls examples/todoapp from Bun with its generated client. It
// needs Bun, the npm registry the first time, and a workspace with examples.
func TestClientTSTodoapp(t *testing.T) {
	if os.Getenv("ORIGO_TEST_BUN") != "1" {
		t.Skip("set ORIGO_TEST_BUN=1 to call todoapp with Bun")
	}
	realAppEnv(t)
	t.Setenv("TODOAPP_DB", "memory")
	const examples = "../../examples"
	dir := t.TempDir()
	var errOut bytes.Buffer
	args := []string{"-C", examples, "-p", "./todoapp", "client:ts", "-o", filepath.Join(dir, "api.ts")}
	if code := run(t.Context(), args, env{stdout: io.Discard, stderr: &errOut, build: goBuild}); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	script, err := os.ReadFile("testdata/todoapp.ts")
	if err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(dir, "main.ts")
	if err := os.WriteFile(main, script, 0o600); err != nil {
		t.Fatal(err)
	}

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	bin, cleanup, err := goBuild(t.Context(), examples, "./todoapp", os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	if cleanup != nil {
		defer cleanup()
	}
	app := exec.CommandContext(t.Context(), bin)
	app.Env = append(os.Environ(), "TODOAPP_ADDR="+addr)
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = app.Process.Kill()
		_ = app.Wait()
	}()
	within(t, "todoapp", func() bool {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/healthz", nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		_ = res.Body.Close()
		return true
	})

	for _, args := range [][]string{
		{"bunx", "-p", "typescript@7.1.2", "tsc", "--ignoreConfig", "--noEmit", "--strict", "--moduleResolution", "bundler", "--module", "esnext",
			"--target", "es2022", "--lib", "es2022,dom", "--types", "", main},
		{"bun", "run", main, "http://" + addr},
	} {
		if out, err := exec.CommandContext(t.Context(), args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}

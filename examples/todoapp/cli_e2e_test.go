package main

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func runCLIBinary(t *testing.T, bin, dbPath, stdin string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), bin, args...)
	cmd.Env = append(os.Environ(), "TODOAPP_DB="+dbPath)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			code = exitErr.ExitCode()
		} else {
			t.Fatalf("exec %v failed unexpectedly: %v", args, err)
		}
	}
	return outBuf.String(), errBuf.String(), code
}

func TestTodoAppCLIE2E(t *testing.T) {
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "todoapp")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build todoapp binary: %v\n%s", err, out)
	}
	dbPath := filepath.Join(tmp, "store.json")

	t.Run("help variants and mcp help", func(t *testing.T) {
		for _, args := range [][]string{{"--help"}, {"-h"}, {"-help"}, {"help"}} {
			out, errOut, code := runCLIBinary(t, bin, dbPath, "", args...)
			if code != 0 || errOut != "" {
				t.Fatalf("%v: code=%d stderr=%q", args, code, errOut)
			}
			has(t, out, "todo create", "todo delete", "release check --version ... [+", "ops status", "admin delete-all", "admin sweep", "mcp")
			hasNot(t, out, "--confirmVersion")
		}
		for _, args := range [][]string{{"help", "mcp"}, {"mcp", "--help"}, {"mcp", "-h"}, {"mcp", "-help"}} {
			out, errOut, code := runCLIBinary(t, bin, dbPath, "", args...)
			if code != 0 || errOut != "" || !strings.Contains(out, "mcp") {
				t.Fatalf("%v: code=%d out=%q err=%q", args, code, out, errOut)
			}
		}
		out, errOut, code := runCLIBinary(t, bin, dbPath, "", "release", "check", "--help")
		if code != 0 || errOut != "" {
			t.Fatalf("release check --help: code=%d stderr=%q", code, errOut)
		}
		has(t, out, "--confirmVersion", "--contactPhone", "--tags")
		out, errOut, code = runCLIBinary(t, bin, dbPath, "", "todo", "delete", "--help")
		if code != 0 || errOut != "" {
			t.Fatalf("todo delete --help: code=%d stderr=%q", code, errOut)
		}
		has(t, out, "todo delete", "--yes", "Prompts interactively on CLI unless --yes is passed.")
	})

	t.Run("suffix and typo suggestions", func(t *testing.T) {
		for _, tc := range []struct {
			args []string
			want string
		}{
			{[]string{"summary"}, "todo summary"},
			{[]string{"list", "--authorization", "ada"}, "todo list"},
			{[]string{"export"}, "todo export"},
			{[]string{"todo", "creat"}, "todo create"},
		} {
			out, errOut, code := runCLIBinary(t, bin, dbPath, "", tc.args...)
			if code != 2 || out != "" {
				t.Fatalf("%v: code=%d out=%q err=%q", tc.args, code, out, errOut)
			}
			has(t, errOut, "unknown command:", "Did you mean:", tc.want)
		}
	})

	t.Run("prefix commands suggest valid subcommands", func(t *testing.T) {
		out, errOut, code := runCLIBinary(t, bin, dbPath, "", "todo")
		if code != 2 || out != "" {
			t.Fatalf("todo prefix: code=%d out=%q", code, out)
		}
		has(t, errOut, "unknown command: todo", "todo create", "todo list", "todo delete")

		out, errOut, code = runCLIBinary(t, bin, dbPath, "", "admin")
		if code != 2 || out != "" {
			t.Fatalf("admin prefix: code=%d out=%q", code, out)
		}
		has(t, errOut, "unknown command: admin", "admin delete-all", "admin sweep")
	})

	t.Run("ops status stays lazy before create", func(t *testing.T) {
		out, errOut, code := runCLIBinary(t, bin, dbPath, "", "ops", "status")
		if code != 0 {
			t.Fatalf("ops status: code=%d err=%q", code, errOut)
		}
		has(t, out, "Version:           0.4.0", "Todos:             0", "Sweeps:            0", "Audit initialized: false", dbPath)
	})

	t.Run("create list get summary export across invocations", func(t *testing.T) {
		out, errOut, code := runCLIBinary(t, bin, dbPath, "", "todo", "create", "Milk", "--authorization", "ada")
		if code != 0 {
			t.Fatalf("create 1: code=%d err=%q", code, errOut)
		}
		has(t, out, `"id": 1`, `"title": "Milk"`, `"by": "ada"`)

		// Single-dash flags and InTransform whitespace trimming.
		out, errOut, code = runCLIBinary(t, bin, dbPath, "", "todo", "create", "-title=  Sourdough  ", "-authorization=ada")
		if code != 0 {
			t.Fatalf("create 2: code=%d err=%q", code, errOut)
		}
		has(t, out, `"id": 2`, `"title": "Sourdough"`)

		out, errOut, code = runCLIBinary(t, bin, dbPath, "", "todo", "list", "--authorization", "ada", "--trace-id", "cli-trace")
		if code != 0 {
			t.Fatalf("list: code=%d err=%q", code, errOut)
		}
		has(t, out, `"for": "ada"`, `"trace": "cli-trace"`, `"Milk"`, `"Sourdough"`)

		out, errOut, code = runCLIBinary(t, bin, dbPath, "", "todo", "get", "2")
		if code != 0 {
			t.Fatalf("get 2: code=%d err=%q", code, errOut)
		}
		has(t, out, `"title": "Sourdough"`)

		// Negative integer remains a positional argument rather than an unknown flag.
		_, errOut, code = runCLIBinary(t, bin, dbPath, "", "todo", "get", "-1")
		if code != 2 {
			t.Fatalf("get -1: code=%d err=%q", code, errOut)
		}
		has(t, errOut, "must be at least 1")

		out, errOut, code = runCLIBinary(t, bin, dbPath, "", "todo", "summary")
		if code != 0 {
			t.Fatalf("summary: code=%d err=%q", code, errOut)
		}
		has(t, out, "Version: 0.4.0", "Todos:   2")

		out, errOut, code = runCLIBinary(t, bin, dbPath, "", "todo", "export")
		if code != 0 {
			t.Fatalf("export: code=%d err=%q", code, errOut)
		}
		if out != "id,title,by\n1,Milk,ada\n2,Sourdough,ada\n" {
			t.Fatalf("unexpected CSV export:\n%q", out)
		}
	})

	t.Run("release check validates 41-rule inputs", func(t *testing.T) {
		out, errOut, code := runCLIBinary(
			t, bin, dbPath, "",
			"release", "check",
			"--version", "1.2.3",
			"--confirmVersion", "1.2.3",
			"--channel", "stable",
			"--slug", "v1-launch",
			"--color", "#38bdf8",
			"--host", "api.example.com",
			"--bindIp", "127.0.0.1",
			"--network", "10.0.0.0/8",
			"--releaseAt", "2026-12-05T12:00:00Z",
			"--contactPhone", "+14155552671",
			"--tags", "go",
			"--tags", "api",
			"--minReplicas", "2",
			"--maxReplicas", "4",
			"--authorization", "ada",
		)
		if code != 0 {
			t.Fatalf("valid release check: code=%d err=%q", code, errOut)
		}
		has(t, out, `"version": "1.2.3"`, `"channel": "stable"`)

		_, errOut, code = runCLIBinary(
			t, bin, dbPath, "",
			"release", "check",
			"--version", "1.2.3",
			"--confirmVersion", "1.2.4",
			"--tags", "go",
			"--tags", "go",
			"--minReplicas", "4",
			"--maxReplicas", "2",
			"--authorization", "ada",
		)
		if code != 2 {
			t.Fatalf("invalid release check: code=%d err=%q", code, errOut)
		}
		has(t, errOut, "confirmVersion", "tags", "maxReplicas")
	})

	t.Run("dynamic and static confirmations plus cron sweep", func(t *testing.T) {
		_, errOut, code := runCLIBinary(t, bin, dbPath, "n\n", "todo", "delete", "1", "--authorization", "ada")
		if code != 2 {
			t.Fatalf("declined delete: code=%d err=%q", code, errOut)
		}
		has(t, errOut, "Delete todo #1? [y/N]:", "command aborted")

		out, errOut, code := runCLIBinary(t, bin, dbPath, "y\n", "todo", "delete", "1", "--authorization", "ada")
		if code != 0 {
			t.Fatalf("accepted delete: code=%d err=%q", code, errOut)
		}
		has(t, errOut, "Delete todo #1? [y/N]:")
		has(t, out, `"id": 1`, `"title": "Milk"`)

		_, errOut, code = runCLIBinary(t, bin, dbPath, "", "todo", "get", "1")
		if code != 5 {
			t.Fatalf("get deleted: code=%d err=%q", code, errOut)
		}

		out, errOut, code = runCLIBinary(t, bin, dbPath, "", "todo", "delete", "2", "--yes", "--authorization", "ada")
		if code != 0 {
			t.Fatalf("delete --yes: code=%d err=%q", code, errOut)
		}
		has(t, out, `"id": 2`, `"title": "Sourdough"`)

		_, errOut, code = runCLIBinary(t, bin, dbPath, "n\n", "admin", "delete-all", "--authorization", "root")
		if code != 2 {
			t.Fatalf("declined delete-all: code=%d err=%q", code, errOut)
		}
		has(t, errOut, "Delete all todos? [y/N]:")

		_, errOut, code = runCLIBinary(t, bin, dbPath, "", "admin", "delete-all", "-yes", "-authorization", "root")
		if code != 0 {
			t.Fatalf("delete-all -yes: code=%d err=%q", code, errOut)
		}

		out, errOut, code = runCLIBinary(t, bin, dbPath, "", "admin", "sweep", "--authorization", "root")
		if code != 0 {
			t.Fatalf("admin sweep: code=%d err=%q", code, errOut)
		}
		has(t, out, `"sweeps": 1`)

		out, errOut, code = runCLIBinary(t, bin, dbPath, "", "ops", "status")
		if code != 0 {
			t.Fatalf("ops status after sweep: code=%d err=%q", code, errOut)
		}
		has(t, out, "Todos:             0", "Sweeps:            1")
	})

	t.Run("mcp stdio initialize and batch", func(t *testing.T) {
		stdin := strings.Join([]string{
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"e2e","version":"0.4.0"}}}`,
			`[{"jsonrpc":"2.0","id":2,"method":"resources/list"},{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"todo://status"}}]`,
		}, "\n") + "\n"
		out, errOut, code := runCLIBinary(t, bin, dbPath, stdin, "mcp")
		if code != 0 {
			t.Fatalf("mcp stdio: code=%d err=%q", code, errOut)
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if len(lines) != 2 {
			t.Fatalf("mcp lines = %d (%q)", len(lines), out)
		}
		var batch []map[string]any
		if err := json.Unmarshal([]byte(lines[1]), &batch); err != nil || len(batch) != 2 {
			t.Fatalf("mcp batch = %s (%v)", lines[1], err)
		}
		has(t, lines[1], "todo://status", `\"sweeps\":1`)
	})

	t.Run("startup banner printed on serve", func(t *testing.T) {
		var errBuf syncBuffer
		cmd := exec.CommandContext(t.Context(), bin)
		cmd.Env = append(os.Environ(), "TODOAPP_DB="+dbPath, "TODOAPP_ADDR=127.0.0.1:0")
		cmd.Stderr = &errBuf
		if err := cmd.Start(); err != nil {
			t.Fatalf("start server: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(errBuf.String(), "╰") {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatalf("signal interrupt: %v", err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatalf("server exit: %v\n%s", err, errBuf.String())
		}
		banner := errBuf.String()
		has(t, banner, "╭", "╰", "gowuwu", "Todos", "v0.4.0", "http://127.0.0.1:", "/openapi.json", "/docs", "MCP", "/mcp", "http, cli, mcp, cron")
	})
}

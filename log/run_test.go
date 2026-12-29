package log_test

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"fmt"
	stdlog "log"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/log"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
)

// child runs the app of TestRun, whose log goes to standard output.
func child(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], append([]string{"-test.run=^TestRun$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "ORIGO_TEST_RUN=1", "ORIGO_TEST_LEVEL=info,web/middleware=debug")
	return cmd
}

// serve runs the server of cmd until path answered and returns its log.
func serve(t *testing.T, cmd *exec.Cmd, path string) string {
	t.Helper()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	timeout := time.AfterFunc(30*time.Second, func() { _ = cmd.Process.Kill() })
	defer timeout.Stop()
	var got strings.Builder
	for lines := bufio.NewScanner(out); lines.Scan(); {
		got.WriteString(lines.Text() + "\n")
		if addr, ok := strings.CutPrefix(lines.Text(), "ready "); ok {
			if resp, err := http.Get("http://" + addr + path); err == nil { // a panic closes the connection
				_ = resp.Body.Close()
			}
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Error(err)
			}
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Error(err)
	}
	return got.String()
}

// requestID returns the request_id of a line of the text format.
func requestID(line string) string {
	_, after, _ := strings.Cut(line, " request_id=")
	return strings.TrimSpace(after)
}

type ping struct {
	Pong string `json:"pong"`
}

func runApp() {
	os.Args = append(os.Args[:1], os.Args[slices.Index(os.Args, "--")+1:]...)
	origo.Run(origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"LOG_CHANNEL": "stdout", "LOG_LEVEL": os.Getenv("ORIGO_TEST_LEVEL")}),
		Config: origo.Config{
			Channels: []core.Channel{
				web.New(web.Config{
					Addr:                  "127.0.0.1:0",
					DisableStartupMessage: true,
					OnReady:               func(addr string) { fmt.Println("ready " + addr) },
					Middleware: []func(http.Handler) http.Handler{func(next http.Handler) http.Handler {
						return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							if r.URL.Path == "/panic" {
								panic("in a middleware")
							}
							if r.URL.Path == "/abort" {
								panic(http.ErrAbortHandler)
							}
							next.ServeHTTP(w, r)
						})
					}},
				}),
				cli.New(cli.Config{}),
				mcp.New(mcp.Config{}),
			},
		},
		Register: func(a *core.App) {
			a.CLI("ping").MCP("ping").HTTP("GET /ping").Command(func(ctx context.Context, _ core.NoInput) (ping, core.NoErrors) {
				slog.InfoContext(log.With(ctx, "tenant", 7), "pinged")
				stdlog.Print("from the log package")
				return ping{"pong"}, nil
			})
		},
	})
}

// TestRun runs Run in child processes, because it changes slog's default logger
// and uses the standard streams.
func TestRun(t *testing.T) {
	if os.Getenv("ORIGO_TEST_RUN") == "1" {
		runApp()
		os.Exit(0) // before the test binary writes PASS to the standard output
	}
	checkLog := func(t *testing.T, output, channel string) {
		t.Helper()
		for _, want := range []string{`level=INFO msg=pinged tenant=7`, "channel=" + channel, `msg="from the log package"`} {
			if !strings.Contains(output, want) {
				t.Errorf("no %s in the log:\n%s", want, output)
			}
		}
	}

	t.Run("CLI", func(t *testing.T) {
		var stderr strings.Builder
		cmd := child(t, "ping")
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v\n%s", err, stderr.String())
		}
		var got ping
		if err := json.Unmarshal(out, &got); err != nil || got.Pong != "pong" {
			t.Errorf("standard output is not only the result: %v\n%s", err, out)
		}
		checkLog(t, stderr.String(), "cli")
	})

	t.Run("MCP on stdio", func(t *testing.T) {
		var stderr strings.Builder
		cmd := child(t, "mcp")
		cmd.Stderr = &stderr
		cmd.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ping","arguments":{}}}
`)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v\n%s", err, stderr.String())
		}
		messages := slices.Collect(strings.Lines(string(out)))
		if len(messages) != 2 {
			t.Errorf("standard output has %d lines, want the 2 responses:\n%s", len(messages), out)
		}
		for _, m := range messages {
			var got struct {
				Version string `json:"jsonrpc"`
			}
			if err := json.Unmarshal([]byte(m), &got); err != nil || got.Version != "2.0" {
				t.Errorf("not a JSON-RPC message: %v\n%s", err, m)
			}
		}
		checkLog(t, stderr.String(), "mcp")
	})

	// Without arguments the app serves, and its log is on standard output.
	t.Run("serve", func(t *testing.T) {
		got := serve(t, child(t), "/ping")
		checkLog(t, got, "http")
		if want := `level=DEBUG msg="GET /ping 200" method=GET path=/ping status=200 duration_ms=`; !strings.Contains(got, want) {
			t.Errorf("no %s in\n%s", want, got)
		}
	})

	t.Run("a panic in a middleware has a request line and an ID", func(t *testing.T) {
		got := serve(t, child(t), "/panic")
		var ids []string
		for line := range strings.Lines(got) {
			switch {
			case strings.Contains(line, `level=ERROR msg="request panicked" method=GET path=/panic panic.value="in a middleware" panic.stack=`) && strings.Contains(line, "run_test.go"),
				strings.Contains(line, `level=DEBUG msg="GET /panic 500" method=GET path=/panic status=500 duration_ms=`):
				ids = append(ids, requestID(line))
			}
		}
		if len(ids) != 2 || ids[0] == "" || ids[0] != ids[1] {
			t.Errorf("IDs of the two lines = %q\n%s", ids, got)
		}
		if !strings.Contains(got, `level=WARN msg="http: panic serving`) {
			t.Errorf("the panic did not reach net/http:\n%s", got)
		}
	})

	t.Run("an aborted request is no panic", func(t *testing.T) {
		got := serve(t, child(t), "/abort")
		if strings.Contains(got, "panic") || !strings.Contains(got, `msg="GET /abort 500"`) {
			t.Errorf("log = %s", got)
		}
	})

	t.Run("a panic in a middleware is a warning", func(t *testing.T) {
		cmd := child(t)
		cmd.Env = append(cmd.Env, "ORIGO_TEST_LEVEL=warning")
		got := serve(t, cmd, "/panic")
		if !strings.Contains(got, `level=WARN msg="http: panic serving`) || !strings.Contains(got, "in a middleware") || strings.Contains(got, "level=INFO") {
			t.Errorf("log = %s", got)
		}
	})
}

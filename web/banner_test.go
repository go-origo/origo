package web

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/term"
)

func TestFormatListenURL(t *testing.T) {
	for _, tc := range []struct {
		addr string
		want string
	}{
		{"[::]:8080", "http://127.0.0.1:8080"},
		{"0.0.0.0:9090", "http://127.0.0.1:9090"},
		{"127.0.0.1:8080", "http://127.0.0.1:8080"},
		{"[::1]:8443", "http://[::1]:8443"},
	} {
		if got := formatListenURL(tc.addr); got != tc.want {
			t.Errorf("formatListenURL(%q) = %q, want %q", tc.addr, got, tc.want)
		}
	}
}

func TestStartupBannerRenderAndServe(t *testing.T) {
	var out bytes.Buffer
	ready := make(chan string, 1)
	srv := New(Config{
		Addr:          "127.0.0.1:0",
		Title:         "Todos",
		Version:       "0.4.0",
		Docs:          &DocsConfig{},
		StartupOutput: &out,
		OnReady:       func(addr string) { ready <- addr },
	})
	app := boot.New(core.App{}, srv)
	app.HTTP("GET /ping").Command(func(context.Context, core.NoInput) (string, core.NoErrors) { return "pong", nil })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- app.Exec(ctx) }()

	bound := <-ready
	cancel()
	if err := <-done; err != nil && err != context.Canceled {
		t.Fatalf("Exec = %v", err)
	}

	got := out.String()
	for _, want := range []string{"╭", "╰", "◎", "origo", "Todos", "v0.4.0", "http://" + bound, "/openapi.json", "/docs", "Channels", "http", "Runtime", "Handlers 1"} {
		if !strings.Contains(got, want) {
			t.Fatalf("startup banner missing %q:\n%s", want, got)
		}
	}

	// Colored banner aligns cleanly and emits ANSI escapes.
	srv.mounts = []mountedRoute{{label: "MCP", path: "/mcp"}}
	srv.channels = []string{"http", "cli", "mcp", "cron"}
	colored := srv.startupBanner("[::]:8080", true)
	for _, want := range []string{term.Brand, term.Green, term.Cyan, term.Pink, "MCP", "http, cli, mcp, cron", "http://127.0.0.1:8080", "([::]:8080)"} {
		if !strings.Contains(colored, want) {
			t.Fatalf("colored banner missing %q:\n%s", want, colored)
		}
	}
	lines := strings.Split(strings.TrimSuffix(colored, "\n"), "\n")
	wantW := term.VisibleLen(lines[0])
	for i, l := range lines {
		if term.VisibleLen(l) != wantW {
			t.Fatalf("colored banner line %d visible len = %d, want %d: %q", i, term.VisibleLen(l), wantW, l)
		}
	}
}

func TestDisableStartupMessage(t *testing.T) {
	var out bytes.Buffer
	ready := make(chan string, 1)
	srv := New(Config{
		Addr:                  "127.0.0.1:0",
		DisableStartupMessage: true,
		StartupOutput:         &out,
		OnReady:               func(addr string) { ready <- addr },
	})
	app := boot.New(core.App{}, srv)
	app.HTTP("GET /ok").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(channel.Key{}, ctx) }()

	<-ready
	cancel()
	if err := <-done; err != nil && err != context.Canceled {
		t.Fatalf("Serve = %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected silent startup when DisableStartupMessage is true, got:\n%s", out.String())
	}
}

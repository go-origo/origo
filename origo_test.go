package origo

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

type greetIn struct {
	Name string `json:"name"`
}

type greetOut struct {
	Message string `json:"message"`
}

func greet(_ context.Context, in greetIn) (greetOut, core.NoErrors) {
	return greetOut{Message: "hi " + in.Name}, nil
}

func register(app *core.App) {
	app.HTTP("POST /greet").CLI("greet").MCP("greet").Command(greet)
}

func TestChannelsFollowConfig(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		want []string
	}{
		{"none", Config{}, nil},
		{"http", Config{HTTP: &web.Config{}}, []string{"http"}},
		{"cli", Config{CLI: &cli.Config{}}, []string{"cli"}},
		{"mcp", Config{MCP: &mcp.Config{}}, []string{"mcp"}},
		{"ws", Config{WS: &ws.Config{}}, []string{"ws"}},
		{"cron", Config{Cron: &cron.Config{}}, []string{"cron"}},
		{"all", Config{
			HTTP: &web.Config{}, CLI: &cli.Config{}, MCP: &mcp.Config{}, WS: &ws.Config{}, Cron: &cron.Config{},
		}, []string{"http", "cli", "mcp", "ws", "cron"}},
		{"extra", Config{Channels: []core.Channel{customChannel{}}}, []string{"custom"}},
	}
	all := []string{"http", "cli", "mcp", "ws", "cron", "custom"}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := newApp(tc.cfg)
			if err := app.Build(); err != nil {
				t.Fatal(err)
			}
			for _, name := range all {
				_, err := app.Channel(channel.Key{}, name)
				got := err == nil
				want := false
				for _, w := range tc.want {
					want = want || w == name
				}
				if got != want {
					t.Errorf("channel %q present = %v, want %v (err %v)", name, got, want, err)
				}
			}
		})
	}
}

func TestNoChannelsHasNothingToServe(t *testing.T) {
	app := newApp(Config{})
	err := app.Exec(t.Context())
	if err == nil || !strings.Contains(err.Error(), "nothing to serve") {
		t.Fatalf("Exec = %v, want nothing to serve", err)
	}
}

func TestAppConfigFillsChannels(t *testing.T) {
	cfg := Config{
		App:  AppConfig{Name: "Greeter", Version: "1.2.3", Description: "Says hi"},
		HTTP: &web.Config{},
		CLI:  &cli.Config{},
		MCP:  &mcp.Config{},
	}
	app := newApp(cfg)
	register(app)

	var doc struct {
		Info struct {
			Title       string `json:"title"`
			Version     string `json:"version"`
			Description string `json:"description"`
		} `json:"info"`
	}
	spec, err := web.Spec(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(spec, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Info.Title != "Greeter" || doc.Info.Version != "1.2.3" || doc.Info.Description != "Says hi" {
		t.Errorf("OpenAPI info = %+v", doc.Info)
	}

	if info := mcpServerInfo(t, app); info.Name != "Greeter" || info.Version != "1.2.3" {
		t.Errorf("MCP serverInfo = %+v", info)
	}

	if cfg.HTTP.Title != "" || cfg.CLI.Name != "" || cfg.MCP.Name != "" || cfg.MCP.Version != "" {
		t.Error("New changed the caller's channel configs")
	}
}

func TestChannelValuesWinOverAppConfig(t *testing.T) {
	app := newApp(Config{
		App:  AppConfig{Name: "Greeter", Version: "1.2.3"},
		HTTP: &web.Config{Title: "API title", Version: "9.9.9"},
		CLI:  &cli.Config{},
		MCP:  &mcp.Config{Name: "tools", Version: "2.0.0"},
	})
	register(app)
	spec, err := web.Spec(app)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(spec, []byte(`"title":"API title"`)) || !bytes.Contains(spec, []byte(`"version":"9.9.9"`)) {
		t.Errorf("OpenAPI info lost channel values: %s", spec)
	}
	if info := mcpServerInfo(t, app); info.Name != "tools" || info.Version != "2.0.0" {
		t.Errorf("MCP serverInfo = %+v", info)
	}
}

func TestDuplicateChannelFailsBuild(t *testing.T) {
	app := newApp(Config{Channels: []core.Channel{customChannel{}, customChannel{}, nil}})
	err := app.Build()
	if err == nil || !strings.Contains(err.Error(), `channel "custom" is registered twice`) ||
		!strings.Contains(err.Error(), "channel is nil") {
		t.Fatalf("Build = %v", err)
	}
}

func TestBuiltinChannelInChannelsFailsBuild(t *testing.T) {
	tests := []struct {
		ch    core.Channel
		field string
	}{
		{web.New(web.Config{}), "HTTP"},
		{cli.New(cli.Config{}), "CLI"},
		{mcp.New(mcp.Config{}), "MCP"},
		{ws.New(ws.Config{}), "WS"},
		{cron.New(cron.Config{}), "Cron"},
	}
	for _, tc := range tests {
		t.Run(tc.field, func(t *testing.T) {
			err := newApp(Config{Channels: []core.Channel{tc.ch}}).Build()
			want := "configured with Config." + tc.field + ", not Config.Channels"
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("Build = %v, want %q", err, want)
			}
		})
	}
}

func TestBuiltinChannelTwiceFailsBuild(t *testing.T) {
	err := newApp(Config{HTTP: &web.Config{}, Channels: []core.Channel{web.New(web.Config{})}}).Build()
	if err == nil || !strings.Contains(err.Error(), `channel "http" is registered twice`) {
		t.Fatalf("Build = %v", err)
	}
}

type customChannel struct{}

func (customChannel) Name() string                          { return "custom" }
func (customChannel) Attach(channel.Key, *core.Built) error { return nil }

func TestBuildCallsRoutes(t *testing.T) {
	called := false
	a, err := build(Options[core.App]{
		Config: Config{HTTP: &web.Config{}},
		Env:    NewEnv(nil),
		Routes: func(app *core.App) {
			called = true
			register(app)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Error("Routes was not called")
	}
	if err := a.Build(); err == nil || !strings.Contains(err.Error(), "channel CLI") {
		t.Fatalf("Build = %v, want the commands registered by Routes", err)
	}
}

func TestBuildAllowsNilRoutes(t *testing.T) {
	a, err := build(Options[core.App]{Env: NewEnv(nil)})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Build(); err != nil {
		t.Fatal(err)
	}
}

func TestBuildRejectsNonStruct(t *testing.T) {
	defer func() {
		if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "not a struct") {
			t.Fatalf("recover = %v", r)
		}
	}()
	_, _ = build(Options[notStruct]{Env: NewEnv(nil)})
}

type notStruct int

func (notStruct) Run() error { return nil }

// TestRun runs Run in a child process, because Run exits.
func TestRun(t *testing.T) {
	if os.Getenv("ORIGO_TEST_RUN") == "1" {
		// The child gets the test flags first; Run reads what follows "--".
		os.Args = append(os.Args[:1], os.Args[slices.Index(os.Args, "--")+1:]...)
		Run(Options[core.App]{
			Config: Config{CLI: &cli.Config{}},
			Routes: func(app *core.App) {
				app.CLI("fail").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[notFound]) {
					return core.NoOutput{}, notFound{}
				})
				app.CLI("greet").Command(greet)
			},
		})
		return
	}
	tests := []struct {
		args     []string
		code     int
		contains string
	}{
		{[]string{"greet", "--name", "Ada"}, 0, `"hi Ada"`},
		{[]string{"fail"}, core.ExitCode(notFound{}), "error: gone"},
		{[]string{"nope"}, 2, "unknown command"},
	}
	for _, tc := range tests {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), os.Args[0], append([]string{"-test.run=^TestRun$", "--"}, tc.args...)...)
			cmd.Env = append(os.Environ(), "ORIGO_TEST_RUN=1")
			out, err := cmd.CombinedOutput()
			code := 0
			if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
				code = exitErr.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if code != tc.code || !strings.Contains(string(out), tc.contains) {
				t.Fatalf("exit %d, output:\n%s\nwant exit %d containing %q", code, out, tc.code, tc.contains)
			}
		})
	}
}

type notFound struct{ core.NotFound[notFound] }

func (notFound) Error() string { return "gone" }

func newApp(cfg Config) *core.App {
	a, err := build(Options[core.App]{Config: cfg, Env: NewEnv(nil)})
	if err != nil {
		panic(err)
	}
	return a
}

type serverInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

func mcpServerInfo(t *testing.T, app mcp.App) serverInfo {
	t.Helper()
	h, err := mcp.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var resp struct {
		Result struct {
			ServerInfo serverInfo `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("initialize = %d %s: %v", w.Code, w.Body, err)
	}
	return resp.Result.ServerInfo
}

func TestDisabledChannelFailsBuild(t *testing.T) {
	app := newApp(Config{HTTP: &web.Config{}})
	app.HTTP("POST /greet").CLI("greet").Command(greet)
	if err := app.Build(); err == nil || !strings.Contains(err.Error(), "channel CLI") {
		t.Fatalf("Build = %v, want a missing CLI channel error", err)
	}
}

func TestNewBuildsAppWithoutRunning(t *testing.T) {
	var out bytes.Buffer
	app, err := New(Options[core.App]{
		Config: Config{
			App:  AppConfig{Name: "greeter"},
			HTTP: &web.Config{},
			CLI:  &cli.Config{Out: &out},
		},
		Routes: func(app *core.App) {
			app.HTTP("POST /greet").CLI("greet").Command(greet)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Exec(t.Context(), "greet", "--name", "Ada"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"hi Ada"`) {
		t.Fatalf("CLI output = %q", out.String())
	}
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "http://localhost/greet", strings.NewReader(`{"name":"Grace"}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"hi Grace"`) {
		t.Fatalf("HTTP = %d %s", w.Code, w.Body)
	}
}

func TestNewAllowsNilRoutes(t *testing.T) {
	app, err := New(Options[core.App]{})
	if err != nil || app == nil {
		t.Fatalf("New = (%v, %v), want non-nil app and nil error", app, err)
	}
}

func TestNewReturnsBuildErrorWithCallerLine(t *testing.T) {
	app, err := New(Options[core.App]{
		Config: Config{HTTP: &web.Config{}},
		Routes: func(app *core.App) {
			app.HTTP("POST /greet").CLI("greet").Command(greet)
		},
	})
	if app != nil {
		t.Fatalf("New returned non-nil app on build error: %v", app)
	}
	if err == nil || !strings.Contains(err.Error(), "channel CLI") || !strings.Contains(err.Error(), "origo_test.go:") {
		t.Fatalf("New err = %v, want missing CLI channel with origo_test.go line", err)
	}
}

type CustomExt[S any] struct {
	core.Ext[S]
	prefix string
}

func (e *CustomExt[S]) Setup(app *core.App) error {
	if e.prefix == "" {
		return errors.New("missing prefix")
	}
	return nil
}

type customApp struct {
	core.Core[customApp]
	CustomExt[customApp]
}

func TestNewWithCustomAppAndExtension(t *testing.T) {
	if app, err := New(Options[customApp]{}); app != nil || err == nil || !strings.Contains(err.Error(), "missing prefix") {
		t.Fatalf("New without prefix = (%v, %v)", app, err)
	}
	app, err := New(Options[customApp]{
		App: customApp{CustomExt: CustomExt[customApp]{prefix: "/api"}},
		Config: Config{
			HTTP: &web.Config{},
		},
		Routes: func(a *customApp) {
			a.HTTP("POST /greet").Command(greet)
		},
	})
	if err != nil || app == nil {
		t.Fatalf("New with prefix = (%v, %v)", app, err)
	}
}

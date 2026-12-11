package origo_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-origo/origo"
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
		cfg  origo.Config
		want []string
	}{
		{"none", origo.Config{}, nil},
		{"http", origo.Config{HTTP: &web.Config{}}, []string{"http"}},
		{"cli", origo.Config{CLI: &cli.Config{}}, []string{"cli"}},
		{"mcp", origo.Config{MCP: &mcp.Config{}}, []string{"mcp"}},
		{"ws", origo.Config{WS: &ws.Config{}}, []string{"ws"}},
		{"cron", origo.Config{Cron: &cron.Config{}}, []string{"cron"}},
		{"all", origo.Config{
			HTTP: &web.Config{}, CLI: &cli.Config{}, MCP: &mcp.Config{}, WS: &ws.Config{}, Cron: &cron.Config{},
		}, []string{"http", "cli", "mcp", "ws", "cron"}},
		{"extra", origo.Config{Channels: []core.Channel{customChannel{}}}, []string{"custom"}},
	}
	all := []string{"http", "cli", "mcp", "ws", "cron", "custom"}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := origo.New(core.App{}, tc.cfg)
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
	app := origo.New(core.App{}, origo.Config{})
	err := app.Exec(t.Context())
	if err == nil || !strings.Contains(err.Error(), "nothing to serve") {
		t.Fatalf("Exec = %v, want nothing to serve", err)
	}
}

func TestAppConfigFillsChannels(t *testing.T) {
	cfg := origo.Config{
		App:  origo.AppConfig{Name: "Greeter", Version: "1.2.3", Description: "Says hi"},
		HTTP: &web.Config{},
		CLI:  &cli.Config{},
		MCP:  &mcp.Config{},
	}
	app := origo.New(core.App{}, cfg)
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
	app := origo.New(core.App{}, origo.Config{
		App:  origo.AppConfig{Name: "Greeter", Version: "1.2.3"},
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
	app := origo.New(core.App{}, origo.Config{
		Channels: []core.Channel{customChannel{}, customChannel{}, nil},
	})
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
			app := origo.New(core.App{}, origo.Config{Channels: []core.Channel{tc.ch}})
			err := app.Build()
			want := "configured with Config." + tc.field + ", not Config.Channels"
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("Build = %v, want %q", err, want)
			}
		})
	}
}

func TestBuiltinChannelTwiceFailsBuild(t *testing.T) {
	app := origo.New(core.App{}, origo.Config{
		HTTP:     &web.Config{},
		Channels: []core.Channel{web.New(web.Config{})},
	})
	if err := app.Build(); err == nil || !strings.Contains(err.Error(), `channel "http" is registered twice`) {
		t.Fatalf("Build = %v", err)
	}
}

type customChannel struct{}

func (customChannel) Name() string                          { return "custom" }
func (customChannel) Attach(channel.Key, *core.Built) error { return nil }

func TestRunCallsRoutesAndReturnsBuildError(t *testing.T) {
	called := false
	err := origo.Run(origo.Options[core.App]{
		Config: origo.Config{Channels: []core.Channel{customChannel{}, customChannel{}}},
		Routes: func(app *core.App) {
			called = true
			register(app)
		},
	})
	if !called {
		t.Error("Routes was not called")
	}
	if err == nil || !strings.Contains(err.Error(), "registered twice") {
		t.Fatalf("Run = %v, want the Build error", err)
	}
}

func TestRunAllowsNilRoutes(t *testing.T) {
	err := origo.Run(origo.Options[core.App]{
		Config: origo.Config{Channels: []core.Channel{nil}},
	})
	if err == nil || !strings.Contains(err.Error(), "channel is nil") {
		t.Fatalf("Run = %v, want the Build error", err)
	}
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
	app := origo.New(core.App{}, origo.Config{HTTP: &web.Config{}})
	app.HTTP("POST /greet").CLI("greet").Command(greet)
	if err := app.Build(); err == nil || !strings.Contains(err.Error(), "channel CLI") {
		t.Fatalf("Build = %v, want a missing CLI channel error", err)
	}
}

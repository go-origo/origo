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
		{"http", Config{Channels: []core.Channel{web.New(web.Config{})}}, []string{"http"}},
		{"cli", Config{Channels: []core.Channel{cli.New(cli.Config{})}}, []string{"cli"}},
		{"mcp", Config{Channels: []core.Channel{mcp.New(mcp.Config{})}}, []string{"mcp"}},
		{"ws", Config{Channels: []core.Channel{ws.New(ws.Config{})}}, []string{"ws"}},
		{"cron", Config{Channels: []core.Channel{cron.New(cron.Config{})}}, []string{"cron"}},
		{"all", Config{
			Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{}), ws.New(ws.Config{}), cron.New(cron.Config{})},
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
		Name: "Greeter", Version: "1.2.3", Description: "Says hi",
		Channels: []core.Channel{
			web.New(web.Config{}),
			cli.New(cli.Config{}),
			mcp.New(mcp.Config{}),
		},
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

	if h := cfg.Channels[0].(*web.Server).Config(channel.Key{}); h.Title != "" {
		t.Errorf("New changed the caller's channel: Title = %q", h.Title)
	}
}

func TestChannelValuesWinOverAppConfig(t *testing.T) {
	app := newApp(Config{
		Name: "Greeter", Version: "1.2.3",
		Channels: []core.Channel{
			web.New(web.Config{Title: "API title", Version: "9.9.9"}),
			cli.New(cli.Config{}),
			mcp.New(mcp.Config{Name: "tools", Version: "2.0.0"}),
		},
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

// Configure sees the configurations of the listed channels as sections, and may change the list.
func TestConfigureChannels(t *testing.T) {
	names := func(a *core.App) string {
		var out []string
		for _, name := range []string{"http", "cli", "mcp"} {
			if a.HasChannel(channel.Key{}, name) {
				out = append(out, name)
			}
		}
		return strings.Join(out, " ")
	}
	for name, tc := range map[string]struct {
		configure   func(*Config)
		want, title string
		err         string
	}{
		"as listed": {func(*Config) {}, "http cli", "listed", ""},
		"section":   {func(c *Config) { Section[web.Config](c).Title = "changed" }, "http cli", "changed", ""},
		"added":     {func(c *Config) { c.Channels = append(c.Channels, mcp.New(mcp.Config{})) }, "http cli mcp", "listed", ""},
		"removed":   {func(c *Config) { c.Channels = c.Channels[:1] }, "http", "listed", ""},
		"replaced":  {func(c *Config) { c.Channels[0] = web.New(web.Config{Title: "other"}) }, "http cli", "other", ""},
		"not there": {func(c *Config) { Section[mcp.Config](c).Path = "/mcp" }, "", "", "Section[mcp.Config]: Channels does not list this channel"},
	} {
		t.Run(name, func(t *testing.T) {
			// The same Options twice: nothing Configure does stays in the caller's.
			o := Options[core.App]{
				Env:      NewEnv(nil),
				Channels: []core.Channel{web.New(web.Config{Title: "listed"}), cli.New(cli.Config{})},
			}
			o.Configure = func(c *Config, _ *Env) { tc.configure(c) }
			for range 2 {
				app, err := New(o)
				if tc.err != "" {
					if err == nil || !strings.Contains(err.Error(), tc.err) {
						t.Fatalf("New = %v, want %q", err, tc.err)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := names(app); got != tc.want {
					t.Errorf("channels %q, want %q", got, tc.want)
				}
				spec, err := web.Spec(app)
				if err != nil || !bytes.Contains(spec, []byte(`"title":"`+tc.title+`"`)) {
					t.Errorf("no title %q (%v): %s", tc.title, err, spec)
				}
				if err := app.Close(t.Context()); err != nil {
					t.Error(err)
				}
			}
			if got := o.Channels[0].(*web.Server).Config(channel.Key{}).Title; len(o.Channels) != 2 || got != "listed" {
				t.Errorf("the caller's channels changed: %d, title %q", len(o.Channels), got)
			}
		})
	}
}

func TestBuiltinChannelTwiceFailsBuild(t *testing.T) {
	err := newApp(Config{Channels: []core.Channel{web.New(web.Config{}), web.New(web.Config{})}}).Build()
	if err == nil || !strings.Contains(err.Error(), `channel "http" is registered twice`) {
		t.Fatalf("Build = %v", err)
	}
}

type customChannel struct{}

func (customChannel) Name() string                          { return "custom" }
func (customChannel) Attach(channel.Key, *core.Built) error { return nil }

func TestBuildCallsRoutes(t *testing.T) {
	called := false
	a, _, err := build(Options[core.App]{
		Config: Config{Channels: []core.Channel{web.New(web.Config{})}},
		Env:    NewEnv(nil),
		Register: func(app *core.App) {
			called = true
			register(app)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Error("Register was not called")
	}
	if err := a.Build(); err == nil || !strings.Contains(err.Error(), "channel CLI") {
		t.Fatalf("Build = %v, want the commands registered by Register", err)
	}
}

func TestBuildAllowsNilRoutes(t *testing.T) {
	a, _, err := build(Options[core.App]{Env: NewEnv(nil)})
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
	_, _, _ = build(Options[notStruct]{Env: NewEnv(nil)})
}

type notStruct int

func (notStruct) Run() error { return nil }

// TestRun runs Run in a child process, because Run exits.
func TestRun(t *testing.T) {
	if os.Getenv("ORIGO_TEST_RUN") == "1" {
		// The child gets the test flags first; Run reads what follows "--".
		os.Args = append(os.Args[:1], os.Args[slices.Index(os.Args, "--")+1:]...)
		Run(Options[core.App]{
			Config: Config{Channels: []core.Channel{cli.New(cli.Config{})}},
			Register: func(app *core.App) {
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
		{[]string{"route:list", "--channel=cli"}, 0, "greet"},
		{[]string{"route:show", "nope"}, core.ExitCode(core.ChannelError(channel.Key{}, core.CategoryNotFound, "x", "x")), "no command matches"},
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
	a, _, err := build(Options[core.App]{Config: cfg, Env: NewEnv(nil)})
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
	app := newApp(Config{Channels: []core.Channel{web.New(web.Config{})}})
	app.HTTP("POST /greet").CLI("greet").Command(greet)
	if err := app.Build(); err == nil || !strings.Contains(err.Error(), "channel CLI") {
		t.Fatalf("Build = %v, want a missing CLI channel error", err)
	}
}

func TestNewBuildsAppWithoutRunning(t *testing.T) {
	var out bytes.Buffer
	app, err := New(Options[core.App]{
		Config: Config{
			Name: "greeter",
			Channels: []core.Channel{
				web.New(web.Config{}),
				cli.New(cli.Config{Out: &out}),
			},
		},
		Register: func(app *core.App) {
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
		Config: Config{Channels: []core.Channel{web.New(web.Config{})}},
		Register: func(app *core.App) {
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
			Channels: []core.Channel{web.New(web.Config{})},
		},
		Register: func(a *customApp) {
			a.HTTP("POST /greet").Command(greet)
		},
	})
	if err != nil || app == nil {
		t.Fatalf("New with prefix = (%v, %v)", app, err)
	}
}

func TestWorkerBroadcast(t *testing.T) {
	hub := core.NewMemoryBroker()
	created := core.Event[greetIn]("created")
	updated := core.KeyedEvent[greetIn]("updated")
	private := core.Event[greetIn]("private")
	var topics []string
	for _, topic := range []string{"created", "updated/7", "private", "unknown"} {
		unsub, err := hub.Subscribe(t.Context(), topic, func([]byte) { topics = append(topics, topic) })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(unsub)
	}
	cfg := Config{Channels: []core.Channel{cli.New(cli.Config{})}, Broker: hub, Broadcast: []core.EventSpec{created, updated}}
	var local int
	app, err := New(Options[core.App]{
		Config: cfg, Env: NewEnv(nil),
		Register: func(a *core.App) {
			a.ON(private).ON(created).Command(func(context.Context, greetIn) (core.NoOutput, core.NoErrors) {
				local++
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := core.WithEvents(t.Context(), app.Events())
	for _, event := range []core.Event[greetIn]{private, "unknown", created} {
		if err := event.Dispatch(ctx, greetIn{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := updated.Dispatch(ctx, "7", greetIn{}); err != nil {
		t.Fatal(err)
	}
	if err := core.Event[string]("created").Dispatch(ctx, "unexpected"); err == nil {
		t.Fatal("accepted a different payload under a public event name")
	}
	if err := core.KeyedEvent[greetIn]("created").Dispatch(ctx, "7", greetIn{}); err == nil {
		t.Fatal("accepted a keyed variant of an unkeyed event")
	}
	if local != 2 || !slices.Equal(topics, []string{"created", "updated/7"}) {
		t.Fatalf("listeners ran %d times, broker saw %v", local, topics)
	}
}

func TestBroadcastConfig(t *testing.T) {
	event := core.Event[int]("count")
	for _, tc := range []struct {
		name   string
		broker core.Broker
		events []core.EventSpec
		want   string
	}{
		{"missing broker", nil, []core.EventSpec{event}, "Broker"},
		{"typed nil", (*core.MemoryBroker)(nil), nil, "Broker"},
		{"nil event", core.NewMemoryBroker(), []core.EventSpec{nil}, "Broadcast[0]"},
		{"invalid name", core.NewMemoryBroker(), []core.EventSpec{core.Event[int]("x/y")}, "invalid event"},
		{"conflict", core.NewMemoryBroker(), []core.EventSpec{event, core.KeyedEvent[int]("count")}, "conflicts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(Options[core.App]{Env: NewEnv(nil), Config: Config{Broker: tc.broker, Broadcast: tc.events}})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("New = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestBroadcastWithWS(t *testing.T) {
	event := core.Event[greetIn]("hello")
	hub := core.NewMemoryBroker()
	var calls int
	unsub, err := hub.Subscribe(t.Context(), event.Name(), func([]byte) { calls++ })
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()
	cfg := Config{Channels: []core.Channel{ws.New(ws.Config{}), web.New(web.Config{})}, Broadcast: []core.EventSpec{core.Event[greetIn]("original")}}
	opts := Options[core.App]{Config: cfg, Env: NewEnv(nil), Configure: func(c *Config, _ *Env) {
		c.Broker = hub
		c.Broadcast[0] = event
	}, Register: func(a *core.App) {
		a.WS("hello").Subscribe(event, func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
	}}
	app, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := event.Dispatch(core.WithEvents(t.Context(), app.Events()), greetIn{}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || cfg.Broadcast[0] == event {
		t.Fatalf("calls=%d, original config=%v", calls, cfg.Broadcast)
	}
	opts.Configure = func(c *Config, _ *Env) { c.Broker = hub; c.Broadcast[0] = core.Event[int]("hello") }
	if _, err := New(opts); err == nil || !strings.Contains(err.Error(), "conflicts") {
		t.Fatalf("expected conflicting WS declaration, got %v", err)
	}
}

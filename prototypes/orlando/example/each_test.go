package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"example.com/todoapp/auth"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

type Blocked struct{ gowuwu.Forbidden[Blocked] }

// Policy chooses its commands by channel. If Exposed were wrong, they would run without it.
type Policy[S any] struct{ gowuwu.Ext[S] }

type policyConfig struct {
	channel gowuwu.Channel
	seen    *[]string
}

func (*Policy[S]) Setup(a *gowuwu.App) {
	cfg := a.Config[policyConfig]()
	a.Each(func(cmd *gowuwu.Command) error {
		for _, ch := range []gowuwu.Channel{gowuwu.HTTP, gowuwu.CLI, gowuwu.MCP, gowuwu.Cron} {
			if cmd.Exposed(ch) {
				*cfg.seen = append(*cfg.seen, cmd.Name+" "+ch.String())
			}
		}
		if cmd.Exposed(cfg.channel) {
			cmd.Wrap(func(c *gowuwu.Ctx[gowuwu.NoInput], next gowuwu.Next) error { return Blocked{} }, Blocked{})
		}
		return nil
	})
}

type policyFirst struct {
	gowuwu.Core[policyFirst]
	Policy[policyFirst]
	web.Routes[policyFirst]
	cli.CommandLine[policyFirst]
	mcp.Tools[policyFirst]
	auth.Auth[policyFirst]
}

type policyLast struct {
	gowuwu.Core[policyLast]
	auth.Auth[policyLast]
	web.Routes[policyLast]
	cli.CommandLine[policyLast]
	mcp.Tools[policyLast]
	Policy[policyLast]
}

type PingCommands interface {
	Ping(c *gowuwu.Ctx[gowuwu.NoInput]) (string, gowuwu.NoErrors)
}
type ping struct{}

func (ping) Ping(c *gowuwu.Ctx[gowuwu.NoInput]) (string, gowuwu.NoErrors) { return "ran", nil }

var pong = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ran")) })

// The order of the extensions in App must not change what a rule protects.
func TestExposedInAnyOrder(t *testing.T) {
	var p PingCommands = ping{}
	for _, ch := range []gowuwu.Channel{gowuwu.HTTP, gowuwu.CLI, gowuwu.MCP} {
		var first, last []string
		authConfig := auth.Config{FindUser: findUser, Login: login}

		a := gowuwu.NewApp[policyFirst](policyConfig{ch, &first}, authConfig)
		a.Branch().Path("/in").Add(p.Ping).Get("/ping").CLI().MCP()
		a.Command(auth.SessionCommands.SignIn).Post("/session").MCP() // connected after it was added
		a.Branch().Path("/in").Handle("GET /pong", pong)
		h, err := a.Handler()
		if err != nil {
			t.Fatal(err)
		}
		runs(t, "policy first", ch, h, a.MCPHandler(), func() error { return a.Exec(t.Context(), "ping", "ping") })

		b := gowuwu.NewApp[policyLast](policyConfig{ch, &last}, authConfig)
		b.Branch().Path("/in").Add(p.Ping).Get("/ping").CLI().MCP()
		b.Command(auth.SessionCommands.SignIn).Post("/session").MCP()
		b.Branch().Path("/in").Handle("GET /pong", pong)
		if h, err = b.Handler(); err != nil {
			t.Fatal(err)
		}
		runs(t, "policy last", ch, h, b.MCPHandler(), func() error { return b.Exec(t.Context(), "ping", "ping") })

		slices.Sort(first)
		slices.Sort(last)
		want := []string{"GET /in/pong http", "ping.ping cli", "ping.ping http", "ping.ping mcp", "session.signIn http", "session.signIn mcp"}
		if !slices.Equal(first, want) || !slices.Equal(last, want) {
			t.Errorf("seen:\n%v\n%v", first, last)
		}
	}
}

func runs(t *testing.T, name string, blocked gowuwu.Channel, h, tools http.Handler, run func() error) {
	t.Helper()
	do := func(h http.Handler, method, path, body string) bool {
		r, w := httptest.NewRequest(method, path, strings.NewReader(body)), httptest.NewRecorder()
		r.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(w, r)
		return strings.Contains(w.Body.String(), "ran") || strings.Contains(w.Body.String(), "token")
	}
	var out bytes.Buffer
	cli.Out = &out
	err := run()
	tool := func(name, args string) string {
		return `{"id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
	}
	login := `{"name":"ada","password":"right"}`
	// A rule on one channel's commands runs on all their channels.
	for what, ran := range map[string]bool{
		"GET /in/ping":        do(h, "GET", "/in/ping", ""),
		"ping on the CLI":     err == nil && strings.Contains(out.String(), "ran"),
		"ping on MCP":         do(tools, "POST", "/", tool("ping_ping", `{}`)),
		"POST /session":       do(h, "POST", "/session", login),
		"signIn on MCP":       do(tools, "POST", "/", tool("session_signIn", login)),
		"Handle GET /in/pong": do(h, "GET", "/in/pong", ""),
	} {
		signIn := strings.Contains(what, "session") || strings.Contains(what, "signIn")
		want := blocked == gowuwu.CLI && signIn || blocked != gowuwu.HTTP && strings.HasPrefix(what, "Handle")
		if ran != want {
			t.Errorf("%s, rule on %v: %s ran=%v, want %v", name, blocked, what, ran, want)
		}
	}
}

type Reason struct {
	OrgID  int    `http:"path=orgID" validate:"required"`
	Reason string `http:"query=reason" validate:"required"`
	Trace  string `http:"header=X-Trace"`
}

type NoReason struct{ gowuwu.Invalid[NoReason] }

func needsReason(c *gowuwu.Ctx[Reason], next gowuwu.Next) error {
	if c.In.Reason == "none" {
		return NoReason{}
	}
	c.Output = nil
	if err := next(c); err != nil {
		return err
	}
	c.Output = strings.Join([]string{c.In.Reason, c.In.Trace, c.CommandName()}, " ")
	return nil
}

// A rule added by Each has the same input as one added by the chain, because web plans the
// paths, the parameters and OpenAPI after every Each. MCP also uses the final name.
func TestWrapInEach(t *testing.T) {
	var p PingCommands = ping{}
	var o OneCommands = ran{}
	a := newApp()
	a.Each(func(cmd *gowuwu.Command) error {
		if cmd.Exposed(gowuwu.MCP) {
			cmd.Wrap(needsReason, NoReason{})
			cmd.Name = "renamed.ping"
		}
		return nil
	})
	a.Add(p.Ping).Get("/orgs/{orgID}/ping").CLI().MCP()
	a.Add(o.Run).Get("/plain")
	a.Mount("POST /mcp", a.MCPHandler())
	h, err := a.Handler()
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string) string {
		r, w := httptest.NewRequest(method, path, strings.NewReader(body)), httptest.NewRecorder()
		r.Header.Set("X-Trace", "t1")
		h.ServeHTTP(w, r)
		return strings.TrimSpace(w.Body.String())
	}
	var out bytes.Buffer
	cli.Out = &out
	if err := a.Exec(t.Context(), "renamed", "ping", "1", "cli"); err != nil {
		t.Error(err)
	}
	for _, x := range []struct{ got, want string }{
		{do("GET", "/orgs/1/ping?reason=why", ""), `"why t1 renamed.ping"`},
		{do("GET", "/orgs/1/ping?reason=none", ""), `"code":"no_reason"`},
		{do("GET", "/orgs/x/ping?reason=why", ""), `"field":"orgID"`},
		{do("GET", "/orgs/1/ping", ""), `"field":"reason"`},
		{do("GET", "/plain", ""), `"ok"`},
		{do("POST", "/mcp", `{"id":1,"method":"tools/call","params":{"name":"renamed_ping","arguments":{"orgID":1,"reason":"tool"}}}`), "tool  renamed.ping"},
		{out.String(), `"cli  renamed.ping"`},
	} {
		if t.Log(strings.TrimSpace(x.got)); !strings.Contains(x.got, x.want) {
			t.Error("want", x.want)
		}
	}

	var doc struct {
		Paths map[string]map[string]struct {
			OperationID string `json:"operationId"`
			Parameters  []struct{ Name, In string }
			Responses   map[string]any
		}
	}
	if err := json.Unmarshal([]byte(do("GET", "/openapi.json", "")), &doc); err != nil {
		t.Fatal(err)
	}
	get, plain := doc.Paths["/orgs/{orgID}/ping"]["get"], doc.Paths["/plain"]["get"]
	if get.OperationID != "renamed.ping" || len(get.Parameters) != 3 || get.Responses["400"] == nil || plain.Parameters != nil || plain.Responses["400"] != nil {
		t.Errorf("OpenAPI:\n%+v\n%+v", get, plain)
	}
}

// A rule added by Each runs where that Each is.
func TestWrapInEachOrder(t *testing.T) {
	var log []string
	add := func(name string) func(*gowuwu.Ctx[gowuwu.NoInput], gowuwu.Next) error {
		return func(c *gowuwu.Ctx[gowuwu.NoInput], next gowuwu.Next) error {
			log = append(log, name)
			return next(c)
		}
	}
	var p PingCommands = ping{}
	a := newApp()
	b := a.Branch().Wrap(add("branch"))
	b.Add(p.Ping).Wrap(add("command"))
	a.Each(func(cmd *gowuwu.Command) error {
		if cmd.Name == "ping.ping" {
			cmd.Wrap(add("each"))
		}
		return nil
	})
	if err := a.Build(); err != nil {
		t.Fatal(err)
	}
	_, err := a.Call(t.Context(), PingCommands.Ping, nil)
	if got := strings.Join(log, " "); got != "each branch command" || err != nil {
		t.Error(got, err)
	}
}

func TestChannelInLogs(t *testing.T) {
	var text, js bytes.Buffer
	slog.New(slog.NewTextHandler(&text, nil)).Info("x", "channel", gowuwu.MCP)
	slog.New(slog.NewJSONHandler(&js, nil)).Info("x", "channel", gowuwu.MCP)
	if !strings.Contains(text.String(), "channel=mcp") || !strings.Contains(js.String(), `"channel":"mcp"`) {
		t.Error(text.String(), js.String())
	}
	for ch, name := range map[gowuwu.Channel]string{0: "", gowuwu.HTTP: "http", gowuwu.CLI: "cli", gowuwu.Cron: "cron", 9: "Channel(9)"} {
		if ch.String() != name {
			t.Error(ch, name)
		}
	}
}

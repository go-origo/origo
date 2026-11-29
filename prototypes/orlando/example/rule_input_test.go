package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

// Rules have an input, as commands do. These tests use the real auth with channels that it
// doesn't know.

// ---- a channel whose messages have headers. It doesn't know auth.

type Queues[S any] struct{ gowuwu.Ext[S] }

func (q *Queues[S]) Queue() *S { return q.Link("queue", "") }

func deliver(ctx context.Context, l *gowuwu.Link, headers map[string]string, data string) error {
	req := l.JSON([]byte(data))
	req.Header = func(name string) string { return headers[name] }
	return l.Run(ctx, req, nil)
}

// ---- a channel without tokens, which knows who writes. It doesn't know auth either.

type message struct{ From string }

type messageKey struct{}

func messageOf(ctx context.Context) (message, bool) {
	m, ok := ctx.Value(messageKey{}).(message)
	return m, ok
}

type Chats[S any] struct{ gowuwu.Ext[S] }

func (c *Chats[S]) OnChat() *S { return c.Link("chat", "") }

func receive(ctx context.Context, l *gowuwu.Link, m message, data string) error {
	return l.Run(context.WithValue(ctx, messageKey{}, m), l.JSON([]byte(data)), nil)
}

// ---- the app

type ruleApp struct {
	gowuwu.Core[ruleApp]
	web.Routes[ruleApp]
	cli.CommandLine[ruleApp]
	mcp.Tools[ruleApp]
	Queues[ruleApp]
	Chats[ruleApp]
	auth.Auth[ruleApp]
}

type ruleCtx[In any] = gowuwu.AppCtx[ruleApp, In]

type SendCommands interface {
	Send(c *ruleCtx[Text]) (string, gowuwu.NoErrors)
	Members(c *ruleCtx[gowuwu.NoInput]) (string, gowuwu.NoErrors)
	Rename(c *ruleCtx[OrgName]) (string, gowuwu.NoErrors)
}

// Its Token is a normal field: it must never be used to sign in.
type Text struct {
	Text  string `validate:"required"`
	Token string
}

type OrgName struct {
	OrgID int `path:"orgID" validate:"required"`
	Name  string
}

type sender struct{ log *[]string }

func (s sender) Send(c *ruleCtx[Text]) (string, gowuwu.NoErrors) {
	*s.log = append(*s.log, c.Ext().MustUser().Name)
	return c.Ext().MustUser().Name + ": " + c.In.Text, nil
}

func (s sender) Members(c *ruleCtx[gowuwu.NoInput]) (string, gowuwu.NoErrors) { return "members", nil }

func (s sender) Rename(c *ruleCtx[OrgName]) (string, gowuwu.NoErrors) { return c.In.Name, nil }

// fromChat is written in the app, the only one that knows both the chat and auth.
func fromChat(c *gowuwu.Ctx[gowuwu.NoInput], next gowuwu.Next) error {
	if m, ok := messageOf(c); ok {
		return next(auth.WithUser(c, auth.User{Name: "chat-" + m.From}))
	}
	return next(c)
}

type NotAMember struct{ gowuwu.Forbidden[NotAMember] }

type Org struct {
	OrgID int `path:"orgID" validate:"required"`
}

func member(c *ruleCtx[Org], next gowuwu.Next) error { // it uses its input and another extension
	if c.In.OrgID != 1 || c.Ext().MustUser().Name != "ada" {
		return NotAMember{}
	}
	return next(c)
}

type Tenant struct {
	Tenant string `header:"X-Tenant" validate:"required,max=5"`
}

func (t *Tenant) InTransform(context.Context) error {
	t.Tenant = strings.ToLower(strings.TrimSpace(t.Tenant))
	return nil
}

func (t *Tenant) CLI(a *cli.Args) error {
	if t.Tenant == "" {
		t.Tenant = "local"
	}
	return nil
}

func newRuleApp(log *[]string, tenants *[]string) *ruleApp {
	a := gowuwu.NewApp[ruleApp](auth.Config{FindUser: findUser})
	a.Bind[SendCommands](sender{log})
	a.Wrap(fromChat)
	a.Add(SendCommands.Send).Post("/send").SignedIn().CLI().MCP().Queue().OnChat()
	orgs := a.Branch().Path("/orgs/{orgID}").SignedIn().Wrap(member, NotAMember{})
	orgs.Add(SendCommands.Members).Get("/members").CLI().MCP()
	orgs.Add(SendCommands.Rename).Put("").Wrap(func(c *gowuwu.Ctx[Tenant], next gowuwu.Next) error {
		*tenants = append(*tenants, c.In.Tenant)
		return next(c)
	}).CLI()
	a.Branch().SignedIn().Handle("POST /page", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out, err := a.Call(r.Context(), SendCommands.Send, Text{Text: "page"})
		if err != nil {
			out = err.Error()
		}
		_, _ = w.Write([]byte(out))
	}))
	a.Mount("POST /mcp", a.MCPHandler())
	return a
}

func TestRuleInput(t *testing.T) {
	var log, tenants []string
	a := newRuleApp(&log, &tenants)
	h, err := a.Handler()
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string, headers ...string) string {
		r, w := httptest.NewRequest(method, path, strings.NewReader(body)), httptest.NewRecorder()
		r.Header.Set("Content-Type", "application/json")
		for i := 0; i < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		h.ServeHTTP(w, r)
		return strings.TrimSpace(w.Body.String())
	}
	check := func(name, got, want string) {
		t.Helper()
		if t.Logf("%-40s %s", name, got); !strings.Contains(got, want) {
			t.Errorf("%s: want %s", name, want)
		}
	}
	text := func(err error) string {
		if err == nil {
			return "ok, user " + log[len(log)-1]
		}
		return err.Error()
	}
	token := []string{"Authorization", "ada"}
	tool := func(name, args string) string {
		return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
	}

	check("HTTP", do("POST", "/send", `{"text":"hi"}`, token...), `"ada: hi"`)
	check("HTTP, bad JSON and nobody: 401 first", do("POST", "/send", `{"text":`), `"code":"sign_in_first"`)
	check("HTTP, token in the body", do("POST", "/send", `{"text":"hi","token":"ada"}`), `"code":"sign_in_first"`)
	check("HTTP, token in the query", do("POST", "/send?token=ada&authorization=ada", `{"text":"hi"}`), `"code":"sign_in_first"`)
	check("HTTP, invalid command input", do("POST", "/send", `{}`, token...), `"field":"text"`)
	check("Call in a handler", do("POST", "/page", "", token...), "ada: page")
	check("handler, nobody", do("POST", "/page", ""), `"code":"sign_in_first"`)

	check("MCP, token in the HTTP header", do("POST", "/mcp", tool("send_send", `{"text":"hi"}`), token...), `ada: hi`)
	check("MCP, token chosen by the model", do("POST", "/mcp", tool("send_send", `{"text":"hi","token":"ada"}`)), "sign in first")
	check("MCP, other name", do("POST", "/mcp", tool("send_send", `{"text":"hi","Authorization":"ada"}`)), "sign in first")
	tools := do("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	check("MCP, the rule's path field is a parameter", tools, `"orgID"`)
	if strings.Contains(strings.ToLower(tools), "authorization") {
		t.Error("the model sees the header", tools)
	}

	send := a.Links("queue")[0]
	ctx := t.Context()
	check("custom channel, message header", text(deliver(ctx, send, map[string]string{"Authorization": "bob"}, `{"text":"hi"}`)), "user bob")
	check("custom channel, token in the message", text(deliver(ctx, send, nil, `{"text":"hi","token":"bob"}`)), "sign in first")
	check("custom channel without headers", text(send.Run(ctx, send.JSON([]byte(`{"text":"hi"}`)), nil)), "sign in first")
	chat := a.Links("chat")[0]
	check("chat, the app's rule gives the user", text(receive(ctx, chat, message{"eve"}, `{"text":"hi"}`)), "user chat-eve")

	call := func(ctx context.Context) error {
		_, err := a.Call(ctx, SendCommands.Send, Text{Text: "hi", Token: "ada"})
		return err
	}
	check("Call, nobody", text(call(ctx)), "sign in first")
	check("Call, WithUser", text(call(auth.WithUser(ctx, auth.User{Name: "tom"}))), "user tom")
	check("Call, WithInput", text(call(gowuwu.WithInput(ctx, auth.Credentials{Token: "kim"}))), "user kim")
	_, err = a.Call(gowuwu.WithInput(auth.WithUser(ctx, auth.User{Name: "ada"}), Org{OrgID: 2}), SendCommands.Members, nil)
	if !errors.Is(err, NotAMember{}) {
		t.Error(err)
	}

	// The rule and the command share OrgID, so they always see the same value.
	rename := func(ctx context.Context, org int) error {
		ctx = gowuwu.WithInput(auth.WithUser(ctx, auth.User{Name: "ada"}), Tenant{Tenant: "a"})
		_, err := a.Call(ctx, SendCommands.Rename, OrgName{OrgID: org, Name: "x"})
		return err
	}
	if err := rename(ctx, 1); err != nil {
		t.Error(err)
	}
	if err := rename(ctx, 2); !errors.Is(err, NotAMember{}) {
		t.Error(err)
	}
	if err := rename(gowuwu.WithInput(ctx, Org{OrgID: 1}), 2); !errors.Is(err, NotAMember{}) {
		t.Error("the rule checked another org:", err)
	}

	check("path field only in the rule", do("GET", "/orgs/1/members", "", token...), `"members"`)
	check("another org", do("GET", "/orgs/2/members", "", token...), `"code":"not_a_member"`)
	check("path field that isn't a number", do("GET", "/orgs/x/members", "", token...), `"field":"orgID"`)
	check("path field, nobody: 401 first", do("GET", "/orgs/x/members", ""), `"code":"sign_in_first"`)
	check("rule and command share a field", do("PUT", "/orgs/1", `{"name":"x"}`, "Authorization", "ada", "X-Tenant", " ACME "), `"x"`)
	check("org in the body too", do("PUT", "/orgs/1", `{"name":"x","orgID":2}`, "Authorization", "ada", "X-Tenant", "a"), `orgID`)
	check("header checked as an input", do("PUT", "/orgs/1", `{"name":"x"}`, "Authorization", "ada", "X-Tenant", "too long"), `at most 5`)
	if !slices.Contains(tenants, "acme") {
		t.Error("InTransform", tenants)
	}

	var doc struct {
		Paths map[string]map[string]struct {
			Security   []map[string][]string
			Parameters []struct{ Name, In string }
			Responses  map[string]any
		}
	}
	if err := json.Unmarshal([]byte(do("GET", "/openapi.json", "")), &doc); err != nil {
		t.Fatal(err)
	}
	put := doc.Paths["/orgs/{orgID}"]["put"]
	t.Logf("OpenAPI PUT: security=%v parameters=%v 401=%v 403=%v", put.Security, put.Parameters, put.Responses["401"] != nil, put.Responses["403"] != nil)
	if len(put.Security) != 1 || len(put.Parameters) != 2 || put.Responses["401"] == nil || put.Responses["403"] == nil {
		t.Error("OpenAPI", put)
	}
	if get := doc.Paths["/orgs/{orgID}/members"]["get"]; len(get.Parameters) != 1 || get.Parameters[0].In != "path" {
		t.Error("OpenAPI", get)
	}
}

func TestRuleInputOnCLI(t *testing.T) {
	for _, x := range []struct{ args, want, tenant string }{
		{"send send hi --authorization ada", `"ada: hi"`, ""},
		{"send send hi --token ada", "sign in first", ""},
		{"send members --orgID 1 --authorization=ada", `"members"`, ""},
		{"send members --orgID 2 --authorization ada", "not a member", ""},
		{"send rename 1 x --authorization ada", `"x"`, "local"},
		{"send rename 1 x --authorization ada --x-tenant ME", `"x"`, "me"},
	} {
		var log, tenants []string
		var out bytes.Buffer
		cli.Out = &out
		if err := newRuleApp(&log, &tenants).Exec(t.Context(), strings.Fields(x.args)...); err != nil {
			out.WriteString(err.Error())
		}
		got := strings.TrimSpace(out.String())
		t.Logf("%-52s %s %v", x.args, got, tenants)
		if got != x.want || strings.Join(tenants, "") != x.tenant {
			t.Error("want", x.want, x.tenant)
		}
	}
}

func TestRuleInputBuildErrors(t *testing.T) {
	type otherType struct {
		Text int
	}
	type otherSource struct {
		Text string `query:"text"`
	}
	type badHeader struct {
		X struct{ Y int } `header:"X"`
	}
	type sameFlag struct {
		X string `header:"Text"`
	}
	show := func(name string, add func(a *ruleApp), want string) {
		t.Helper()
		a := gowuwu.NewApp[ruleApp](auth.Config{FindUser: findUser})
		add(a)
		err := a.Build()
		if t.Logf("%s:\n%v", name, err); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q", name, want)
		}
	}
	show("other type", func(a *ruleApp) {
		a.Add(SendCommands.Send).Wrap(func(c *gowuwu.Ctx[otherType], next gowuwu.Next) error { return next(c) })
	}, "another type or source")
	show("other source", func(a *ruleApp) {
		a.Add(SendCommands.Send).Wrap(func(c *gowuwu.Ctx[otherSource], next gowuwu.Next) error { return next(c) })
	}, "another type or source")
	show("bad header", func(a *ruleApp) {
		a.Add(SendCommands.Send).Wrap(func(c *gowuwu.Ctx[badHeader], next gowuwu.Next) error { return next(c) })
	}, "can't be read from a header")
	show("same CLI flag", func(a *ruleApp) {
		a.Add(SendCommands.Send).CLI().Wrap(func(c *gowuwu.Ctx[sameFlag], next gowuwu.Next) error { return next(c) })
		a.Add(SendCommands.Members)
		a.Add(SendCommands.Rename)
	}, "two meanings")
	show("no path parameter", func(a *ruleApp) {
		a.Add(SendCommands.Members).Get("/members").SignedIn().Wrap(member, NotAMember{})
	}, "must come from the path")
	show("handler without input", func(a *ruleApp) {
		a.Branch().Wrap(member, NotAMember{}).Handle("GET /x", http.NotFoundHandler())
	}, "a handler has no input")
}

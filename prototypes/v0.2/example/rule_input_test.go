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

// Rules have an input, as commands do. These tests use the real auth, which imports no channel.

// ---- the app

type ruleApp struct {
	gowuwu.Core[ruleApp]
	web.Routes[ruleApp]
	cli.CommandLine[ruleApp]
	mcp.Tools[ruleApp]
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
	OrgID int `http:"path=orgID" validate:"required"`
	Name  string
}

type sender struct{ log *[]string }

func (s sender) Send(c *ruleCtx[Text]) (string, gowuwu.NoErrors) {
	*s.log = append(*s.log, c.Ext().MustUser().Name)
	return c.Ext().MustUser().Name + ": " + c.In.Text, nil
}

func (s sender) Members(c *ruleCtx[gowuwu.NoInput]) (string, gowuwu.NoErrors) { return "members", nil }

func (s sender) Rename(c *ruleCtx[OrgName]) (string, gowuwu.NoErrors) { return c.In.Name, nil }

type NotAMember struct{ gowuwu.Forbidden[NotAMember] }

type Org struct {
	OrgID int `http:"path=orgID" validate:"required"`
}

func member(c *ruleCtx[Org], next gowuwu.Next) error { // it uses its input and another extension
	if c.In.OrgID != 1 || c.Ext().MustUser().Name != "ada" {
		return NotAMember{}
	}
	return next(c)
}

type Tenant struct {
	Tenant string `http:"header=X-Tenant" cli:"flag=tenant-id" validate:"required,max=5"`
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
	var send SendCommands = sender{log}
	a.Add(send.Send).Post("/send").SignedIn().CLI().MCP()
	orgs := a.Branch().Path("/orgs/{orgID}").SignedIn().Wrap(member, NotAMember{})
	orgs.Add(send.Members).Get("/members").CLI().MCP()
	orgs.Add(send.Rename).Put("").Wrap(func(c *gowuwu.Ctx[Tenant], next gowuwu.Next) error {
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

	ctx := t.Context()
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
		{"send rename 1 x --authorization ada --x-tenant ME", "unknown flag --x-tenant\nusage: send rename --orgID ... [--name] [--authorization] [--tenant-id]", ""},
		{"send rename 1 x --authorization ada --tenant-id ME", `"x"`, "me"},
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
		Text string `http:"query=text"`
	}
	type badHeader struct {
		X struct{ Y int } `http:"header=X"`
	}
	type sameFlag struct {
		X string `cli:"flag=Text"`
	}
	type mixed struct {
		X string `http:"query=x" cli:"flag=x"`
	}
	type noChannel struct {
		Token string `header:"Authorization"`
	}
	type typo struct {
		Page int `http:"qurey=page"`
	}
	type noName struct {
		Token string `mcp:"header"`
	}
	type twoThings struct {
		Token string `http:"header=A,cookie=b"`
	}
	type status struct {
		Status int `http:"status=201"`
	}
	var send SendCommands = sender{}
	show := func(name string, add func(a *ruleApp), want string) {
		t.Helper()
		a := gowuwu.NewApp[ruleApp](auth.Config{FindUser: findUser})
		add(a)
		err := a.Build()
		if t.Logf("%s:\n%v", name, err); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q", name, want)
		}
	}
	show("other type", func(a *ruleApp) { a.Add(send.Send).Wrap(empty[otherType]) }, "another type or source")
	show("other source", func(a *ruleApp) { a.Add(send.Send).Wrap(empty[otherSource]) }, "another type or source")
	show("bad header", func(a *ruleApp) { a.Add(send.Send).Wrap(empty[badHeader]) }, "can't be read from a header")
	show("same CLI flag", func(a *ruleApp) { a.Add(send.Send).CLI().Wrap(empty[sameFlag]) }, "two meanings")
	show("query and flag", func(a *ruleApp) { a.Add(send.Send).Wrap(empty[mixed]) }, "can't also have")
	show("no channel", func(a *ruleApp) { a.Add(send.Send).Wrap(empty[noChannel]) }, `write http:"header=Authorization"`)
	show("no name", func(a *ruleApp) { a.Add(send.Send).Wrap(empty[noName]) }, "needs one name")
	show("two things in a tag", func(a *ruleApp) { a.Add(send.Send).Wrap(empty[twoThings]) }, "needs one name")
	show("output tag in an input", func(a *ruleApp) { a.Add(send.Send).Wrap(empty[status]) }, "can't be in an input")
	show("no path parameter", func(a *ruleApp) {
		a.Add(send.Members).Get("/members").SignedIn().Wrap(member, NotAMember{})
	}, "must come from the path")
	show("handler without input", func(a *ruleApp) {
		a.Branch().Wrap(member, NotAMember{}).Handle("GET /x", http.NotFoundHandler())
	}, "a handler has no input")

	// The core checks the tags of every channel, even without that channel.
	a := gowuwu.New()
	a.Wrap(empty[typo])
	if err := a.Build(); err == nil || !strings.Contains(err.Error(), `http has no "qurey"`) {
		t.Error(err)
	}
}

func empty[I any](c *gowuwu.Ctx[I], next gowuwu.Next) error { return next(c) }

// Each channel reads only its own tag. A field with one tag of these never comes from the
// command's input, not even on the other channels.
func TestEachChannelReadsItsTag(t *testing.T) {
	type secrets struct {
		Session string `http:"cookie=session"`
		Key     string `mcp:"header=X-Key"`
		Token   string `cli:"flag=secret"` // the command's input has a Token too
	}
	var got secrets
	var log []string
	var send SendCommands = sender{&log}
	a := gowuwu.NewApp[ruleApp](auth.Config{FindUser: findUser})
	a.Wrap(func(c *gowuwu.Ctx[gowuwu.NoInput], next gowuwu.Next) error {
		return next(auth.WithUser(c, auth.User{Name: "ada"}))
	})
	a.Wrap(func(c *gowuwu.Ctx[secrets], next gowuwu.Next) error { got = c.In; return next(c) })
	a.Add(send.Send).Post("/send").CLI().MCP()
	a.Mount("POST /mcp", a.MCPHandler())
	h, err := a.Handler()
	if err != nil {
		t.Fatal(err)
	}
	post := func(path, body string) {
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Key", "k")
		r.AddCookie(&http.Cookie{Name: "session", Value: "s"})
		w := httptest.NewRecorder()
		if h.ServeHTTP(w, r); w.Code != 200 || !strings.Contains(w.Body.String(), "ada: hi") {
			t.Error(path, w.Code, w.Body)
		}
	}
	check := func(name string, want secrets) {
		t.Helper()
		if t.Logf("%-5s %+v", name, got); got != want {
			t.Errorf("%s: want %+v", name, want)
		}
		got = secrets{}
	}
	post("/send", `{"text":"hi","token":"forged"}`)
	check("HTTP", secrets{Session: "s"})
	post("/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_send","arguments":{"text":"hi","token":"forged"}}}`)
	check("MCP", secrets{Key: "k"})
	cli.Out = &bytes.Buffer{}
	if err := a.Exec(t.Context(), "send", "send", "hi", "--token", "forged", "--secret", "x"); err != nil {
		t.Error(err)
	}
	check("CLI", secrets{Token: "x"})
	if _, err := a.Call(t.Context(), SendCommands.Send, Text{Text: "hi", Token: "forged"}); err != nil {
		t.Error(err)
	}
	check("Call", secrets{})
}

type KeyCommands interface {
	Show(c *ruleCtx[Key]) (string, gowuwu.NoErrors)
}

// In a command, each channel also reads its own tag. On the others it is a normal value.
type Key struct {
	ID string `http:"header=X-ID" cli:"flag=key" mcp:"header=X-MCP-ID"`
}
type keys struct{}

func (keys) Show(c *ruleCtx[Key]) (string, gowuwu.NoErrors) { return "id " + c.In.ID, nil }

func TestCommandTags(t *testing.T) {
	var key KeyCommands = keys{}
	a := gowuwu.NewApp[ruleApp](auth.Config{FindUser: findUser})
	a.Add(key.Show).Get("/key").CLI().MCP()
	a.Mount("POST /mcp", a.MCPHandler())
	h, err := a.Handler()
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string) string {
		r, w := httptest.NewRequest(method, path, strings.NewReader(body)), httptest.NewRecorder()
		r.Header.Set("X-ID", "web")
		r.Header.Set("X-MCP-ID", "mcp")
		h.ServeHTTP(w, r)
		return w.Body.String()
	}
	if got := do("GET", "/key?id=no&iD=no", ""); !strings.Contains(got, "id web") {
		t.Error(got)
	}
	if got := do("POST", "/mcp", `{"id":1,"method":"tools/call","params":{"name":"key_show"}}`); !strings.Contains(got, "id mcp") {
		t.Error(got)
	}
	if got := do("POST", "/mcp", `{"id":1,"method":"tools/call","params":{"name":"key_show","arguments":{"id":"model"}}}`); !strings.Contains(got, "id mcp") {
		t.Error(got)
	}
	if got := do("POST", "/mcp", `{"id":1,"method":"tools/list"}`); !strings.Contains(got, `"properties":{}`) {
		t.Error("the model sees the header", got)
	}
	var out bytes.Buffer
	cli.Out = &out
	if err := a.Exec(t.Context(), "key", "show", "--key", "cli"); err != nil || !strings.Contains(out.String(), "id cli") {
		t.Error(out.String(), err)
	}
}

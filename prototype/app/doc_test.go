package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"example.com/auth"
	"example.com/lang"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

func req(t *testing.T, h http.Handler, want int, part, method, path, body string, head ...string) {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i < len(head); i += 2 {
		r.Header.Set(head[i], head[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != want || !strings.Contains(w.Body.String()+w.Header().Get("Content-Type"), part) {
		t.Errorf("%s %s: %d %s %v, want %d %q", method, path, w.Code, w.Body, w.Header(), want, part)
	}
}

func exposed(cmds []*gowuwu.Command) string {
	got := ""
	for _, c := range cmds {
		got += c.Name + ":"
		for _, ch := range []string{"http", "cli", "mcp", "trpc", "cron", "topic"} {
			if _, ok := c.Exposed(ch); ok {
				got += " " + ch
			}
		}
		got += "\n"
	}
	return got
}

func start() *App { db := OpenDB(); return newApp(db, &Todos{db}) }

func TestApp(t *testing.T) {
	app := start()
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	req(t, h, 201, `"title":"Milk","by":"ada","lang":"it"`, "POST", "/todos", `{"title":" Milk "}`, "Accept-Language", "it", "Authorization", "ada")
	req(t, h, 401, "sign in first", "POST", "/todos", `{`)
	req(t, h, 401, "sign in first", "POST", "/todos", `{"title":"x"}`, "Authorization", "eve")
	req(t, h, 400, `"field":"by"`, "POST", "/todos", `{"title":"x","by":"root"}`, "Authorization", "ada")
	req(t, h, 201, `"title":"Form"`, "POST", "/todos", `title=Form`, "Content-Type", "application/x-www-form-urlencoded", "Authorization", "ada")
	req(t, h, 400, "reserved", "POST", "/todos", `{"title":" inbox "}`, "Authorization", "ada")
	req(t, h, 400, `"field":"title"`, "POST", "/todos", `{"title":""}`, "Authorization", "ada")
	req(t, h, 200, "Buy milk", "GET", "/todos?done=false", "")
	req(t, h, 200, "Oat", "PUT", "/todos/1", `{"title":"Oat","done":true}`)
	req(t, h, 400, "", "PUT", "/todos/1", `{"id":9,"title":"Oat"}`)
	req(t, h, 404, "problem+json", "GET", "/todos/99", "")
	req(t, h, 404, "problem+json", "GET", "/nowhere", "")
	req(t, h, 405, "problem+json", "PATCH", "/todos", "")
	req(t, h, 200, "}\n{", "GET", "/todos/export", "")
	req(t, h, 200, "data: {", "GET", "/todos/export", "", "Accept", "text/event-stream")
	req(t, h, 200, `3`, "POST", "/todos/import", `{"titles":["a"," b ","c"]}`, "Accept-Language", "de", "Authorization", "bob")
	req(t, h, 200, `"title":"b","by":"bob","lang":"de"`, "POST", "/trpc/todos.list", `{}`)
	req(t, h, 200, `"message":"sign in first"`, "POST", "/trpc/todos.create", `{"title":"x"}`)
	req(t, h, 200, `"by":"ada"`, "POST", "/trpc/todos.create", `{"title":"x"}`, "Authorization", "ada")
	req(t, h, 200, `no such procedure`, "POST", "/trpc/todos.delete", `{"id":1}`)
	req(t, h, 200, `"title":"b","by":"bob","lang":"de"`, "GET", "/todos", "")
	req(t, h, 400, "reserved", "POST", "/todos/import", `{"titles":["inbox"]}`, "Authorization", "bob")
	req(t, h, 204, "", "DELETE", "/todos/1", "")
	req(t, h, 200, `"todos_update"`, "POST", "/mcp", `{"id":1,"method":"tools/list"}`)
	req(t, h, 200, `"readOnlyHint":true`, "POST", "/mcp", `{"id":1,"method":"tools/list"}`)
	req(t, h, 200, `{"id":9`, "POST", "/mcp", `{"id":{"id":9},"method":"x"}`)
	if _, err := app.Call(t.Context(), (&Todos{}).Create, NewTodo{Title: "x"}); err == nil || !strings.Contains(err.Error(), "this instance") {
		t.Error(err)
	}
	asForm := []string{"Content-Type", "application/x-www-form-urlencoded", "Authorization", "ada", "Accept-Language", "fr"}
	req(t, h, 303, "", "POST", "/form", "title=FromForm", asForm...)
	req(t, h, 200, `"title":"FromForm","by":"ada","lang":"fr"`, "GET", "/todos", "")
	req(t, h, 400, `"field":"title"`, "POST", "/form", "title=", asForm...)
	req(t, h, 400, "reserved", "POST", "/form", "title=inbox", asForm...)
	req(t, h, 401, "sign in first", "POST", "/form", "title=x", asForm[:2]...)
	for _, part := range []string{"todos.create", "maxLength", `"401"`, "sign in first", `"404"`, `"504"`, "todo not found", "Problem"} {
		req(t, h, 200, part, "GET", "/openapi.json", "")
	}
	want := `todos.cleanup: cli cron
todos.list: http cli mcp trpc
todos.create: http cli trpc
todos.import: http cli
todos.export: http
todos.get: http cli
todos.update: http cli mcp
todos.delete: http cli
POST /form: http
`
	if got := exposed(app.Commands()); got != want {
		t.Errorf("got\n%s", got)
	}
}

func TestCLIAndStdio(t *testing.T) {
	var out bytes.Buffer
	cli.Out = &out
	for _, args := range []string{"help", "--meta Accept-Language=it --meta Authorization=ada todos create --title Milk", "todos update 1 Oat --done", "todos update --id=1 --title Tea", "todos delete 1"} {
		if err := start().Exec(t.Context(), strings.Fields(args)...); err != nil {
			t.Error(args, err)
		}
	}
	if s := out.String(); !strings.Contains(s, `"it"`) || !strings.Contains(s, `"Oat"`) || strings.Contains(s, "export") {
		t.Error(s)
	}
	t.Log(out.String())
	for _, args := range []string{"todos export", "todos get 1 2"} {
		err := start().Exec(t.Context(), strings.Fields(args)...)
		t.Log(args, "=>", err)
		if err == nil {
			t.Error(args)
		}
	}
	mcp.In = strings.NewReader(`{"id":1,"method":"tools/call","params":{"name":"todos_update","arguments":{"id":1,"title":"stdio"}}}` + "\n")
	out.Reset()
	mcp.Out = &out
	if err := start().Exec(t.Context(), "mcp"); err != nil || !strings.Contains(out.String(), "stdio") {
		t.Error(err, out.String())
	}
}

// ---- the smallest cases ----------------------------------------------------

type Hello struct {
	Name string `validate:"required"`
}

func hello(c *gowuwu.Ctx[Hello]) (string, error) { return "hello " + c.In.Name, nil }

func TestNoChannel(t *testing.T) {
	app := gowuwu.New()
	app.Add(hello)
	build(t, app)

	text, err := app.Call(t.Context(), hello, Hello{Name: "Ada"})
	if text != "hello Ada" || err != nil {
		t.Error(text, err)
	}
	_, err = app.Call(t.Context(), hello, Hello{})
	var bad *gowuwu.Error
	if !errors.As(err, &bad) || bad.Kind != gowuwu.KindInvalid {
		t.Error(err)
	}
	t.Log(err)
	t.Log(app.Exec(t.Context()))
	if err := app.Exec(t.Context()); err == nil {
		t.Error("nothing to run, but no error")
	}
}

func TestOnlyWeb(t *testing.T) {
	app := web.New()
	app.Add(hello).Post("/hello")
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	req(t, h, 200, "hello Ada", "POST", "/hello", `{"name":"Ada"}`)
}

// One command, or one group, inside a mux that already exists. No Run.
func TestExistingMux(t *testing.T) {
	todos := &Todos{OpenDB()}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /old", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("old")) })

	update, err := empty().Add(todos.Update).Put("/todos/{id}").Handler()
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle("PUT /todos/{id}", update)

	app := empty()
	app.Add(todos.Cleanup).Post("/hidden")
	g := app.Group().Path("/v2/todos")
	g.Add(todos.List).Get("")
	v2, err := g.Handler()
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle("/v2/", v2)

	req(t, mux, 200, "old", "GET", "/old", "")
	req(t, mux, 200, "Oat", "PUT", "/todos/1", `{"title":"Oat"}`)
	req(t, mux, 400, "title", "PUT", "/todos/1", `{}`)
	req(t, mux, 200, "Oat", "GET", "/v2/todos", "")
	req(t, v2, 404, "", "POST", "/hidden", "") // only what is below the group
	req(t, v2, 404, "", "GET", "/openapi.json", "")
	spec, _ := g.Spec()
	if !strings.Contains(string(spec), "/v2/todos") || strings.Contains(string(spec), "hidden") {
		t.Error(string(spec))
	}
}

// ---- exposure --------------------------------------------------------------

type Channels struct {
	gowuwu.App[Channels]
	web.Routes[Channels]
	cli.CommandLine[Channels]
	mcp.Tools[Channels]
	auth.Auth[Channels]
	lang.Langs[Channels]
}

func channels(db *DB) *Channels { return gowuwu.NewApp[Channels](auth.Config{FindUser: db.FindUser}) }

func TestExposure(t *testing.T) {
	todos := &Todos{OpenDB()}

	nothing := channels(todos.db)
	nothing.Add(todos.Create)
	nothing.Add(todos.List)
	h, err := nothing.Handler()
	if err != nil {
		t.Fatal(err)
	}
	if got := exposed(nothing.Commands()); got != "todos.create:\ntodos.list:\n" {
		t.Error(got)
	}
	req(t, h, 404, "", "GET", "/openapi.json", "")
	t.Log(nothing.Exec(t.Context(), "todos", "list"))
	t.Log(nothing.Exec(t.Context(), "mcp"))
	if err := nothing.Exec(t.Context()); err == nil { // it must not open a port
		t.Error("it ran")
	}

	some := channels(todos.db)
	some.Add(todos.Create).CLI() // one command
	g := some.Group()
	g.Add(todos.List).MCP()
	g.Add(todos.Delete)
	if got := exposed(some.Commands()); got != "" {
		t.Error("before Build:", got)
	}
	if err := some.Build(); err != nil {
		t.Fatal(err)
	}
	if got := exposed(some.Commands()); got != "todos.create: cli\ntodos.list: mcp\ntodos.delete:\n" {
		t.Error(got)
	}

	// A channel can't run a command that isn't connected to it.
	cmd := some.Commands()[2]
	err = cmd.Run(t.Context(), gowuwu.Request{Channel: "mcp"}, func(any) error { t.Error("it ran"); return nil })
	if err == nil || err.Error() != "internal error" {
		t.Error(err)
	}
}

// ---- connecting later ------------------------------------------------------

type todoCommands struct{ create, list *Channels }

func addTodos(app *Channels, todos *Todos) todoCommands { // one file
	return todoCommands{create: app.Add(todos.Create), list: app.Add(todos.List)}
}

func connectTodos(c todoCommands) { // another file
	c.create.Post("/todos").Status(201)
	c.list.Get("/todos").CLI()
}

// billing is a module that connects no channel.
type Billing struct {
	app *gowuwu.Group
}
type Amount struct {
	Cents int `validate:"min=1"`
}
type Receipt struct{ Paid int }

func (b *Billing) charge(c *gowuwu.Ctx[Amount]) (Receipt, error) { return Receipt{c.In.Cents}, nil }
func (b *Billing) Commands(g *gowuwu.Group)                      { g.Add(b.charge); b.app = g }

// Charge is what Go code uses. Users of the module don't see gowuwu.
func (b *Billing) Charge(ctx context.Context, in Amount) (Receipt, error) {
	return b.app.Call(ctx, b.charge, in)
}

// admin is a module that connects its own route.
func admin(g *gowuwu.Group) {
	app := gowuwu.As[web.App](g)
	app.Add(version).Get("/version")
}

func version(c *gowuwu.Ctx[gowuwu.NoInput]) (string, error) { return "1.2", nil }

func TestConnectLater(t *testing.T) {
	billing := &Billing{}
	app := channels(OpenDB())
	connectTodos(addTodos(app, &Todos{OpenDB()}))
	app.Use(billing.Commands)
	app.Command("billing.charge").Post("/charge").MCP() // from a module, by name
	app.Group().Path("/admin").Use(admin)
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	req(t, h, 201, "Milk", "POST", "/todos", `{"title":"Milk"}`, "Authorization", "ada")
	req(t, h, 200, `"paid":5`, "POST", "/charge", `{"cents":5}`)
	req(t, h, 200, `1.2`, "GET", "/admin/version", ``)
	if r, err := billing.Charge(t.Context(), Amount{7}); err != nil || r.Paid != 7 {
		t.Error(r, err)
	}

	noWeb := gowuwu.New()
	noWeb.Use(admin)
	err = noWeb.Build()
	t.Log(err)
	if err == nil || !strings.Contains(err.Error(), "web.App needs web.Routes") {
		t.Error(err)
	}
	lost := gowuwu.NewApp[Channels]()
	lost.Add(hello)
	lost.Command("billing.charge").Post("/charge").Status(201)
	err = lost.Build()
	t.Log(err)
	if err == nil || !strings.Contains(err.Error(), `no command is called "billing.charge"`) {
		t.Error(err)
	}
}

// A library hides gowuwu behind ordinary Go functions.
func NewBilling(rules ...gowuwu.Extension) (*Billing, error) {
	b, app := &Billing{}, gowuwu.New()
	app.Use(b.Commands).Use(rules...)
	return b, app.Build()
}

func TestLibrary(t *testing.T) {
	errStop := gowuwu.Forbidden("no")
	b, err := NewBilling(func(g *gowuwu.Group) {
		g.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
			in, err := c.Input()
			if err != nil {
				return err
			}
			if in.(*Amount).Cents > 100 {
				return errStop
			}
			return next(c)
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Charge(t.Context(), Amount{500}); err != errStop {
		t.Error(err)
	}
	if _, err := b.Charge(t.Context(), Amount{0}); err == nil {
		t.Error("not validated")
	}
}

// ---- errors ----------------------------------------------------------------

func TestErrors(t *testing.T) {
	errQuota := gowuwu.Conflict("no credit left").With(web.Status(402))
	buy := func(c *gowuwu.Ctx[gowuwu.NoInput]) (gowuwu.NoOutput, error) { return nil, errQuota }
	app := web.New()
	app.Add(buy).Name("buy").Post("/buy").Errors(errQuota)
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	req(t, h, 402, `"title":"Payment Required","status":402,"detail":"no credit left"`, "POST", "/buy", "")
	if _, err := app.Call(t.Context(), buy, nil); err != errQuota {
		t.Error(err)
	}
	spec, _ := app.Spec()
	var doc struct {
		Paths map[string]map[string]struct{ Responses map[string]any }
	}
	_ = json.Unmarshal(spec, &doc)
	if doc.Paths["/buy"]["post"].Responses["402"] == nil {
		t.Error(string(spec))
	}

	type keyed struct {
		Key string `header:"Idempotency-Key" validate:"required"`
	}
	app = web.New()
	app.Add(func(c *gowuwu.Ctx[keyed]) (string, error) { return c.In.Key, nil }).Name("k").Post("/k")
	h, _ = app.Handler()
	req(t, h, 400, `"field":"Idempotency-Key"`, "POST", "/k", "")
	req(t, h, 200, `"x"`, "POST", "/k", "", "Idempotency-Key", "x")
}

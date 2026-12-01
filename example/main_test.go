package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"example.com/todoapp/app"
	"example.com/todoapp/auth"
	"example.com/todoapp/ops"
	"example.com/todoapp/todos"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

func init() { slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil))) }

var errLost = errors.New("secret: the db is lost")

// testApp has every channel, and counts the calls of FindUser.
type testApp struct {
	*app.App
	t     *testing.T
	out   *bytes.Buffer // of the CLI
	found *atomic.Int64
}

func newApp(t *testing.T) *testApp {
	x := &testApp{t: t, out: &bytes.Buffer{}, found: &atomic.Int64{}}
	x.App = app.New(auth.Config{FindUser: func(ctx context.Context, token string) (auth.User, error) {
		x.found.Add(1)
		if token == "lost" {
			return auth.User{}, errLost
		}
		return findUser(ctx, token)
	}}, web.New(web.Config{Title: "Todos", Version: "test"}), cli.New(cli.Config{Out: x.out}), mcp.New(mcp.Config{}))
	return x
}

// http answers "201 body".
func (x *testApp) http(method, path, token, body string) string {
	x.t.Helper()
	w := x.response(method, path, token, body)
	return strings.TrimSpace(fmt.Sprint(w.Code, " ", w.Body))
}

func (x *testApp) response(method, path, token, body string) *httptest.ResponseRecorder {
	x.t.Helper()
	h, err := web.Handler(x)
	if err != nil {
		x.t.Fatal(err)
	}
	return serve(h, method, path, token, body)
}

func serve(h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// cli answers the output on one line, or the error.
func (x *testApp) cli(args ...string) string {
	x.out.Reset()
	if err := x.Exec(context.Background(), args...); err != nil {
		return "error: " + err.Error()
	}
	return strings.Join(strings.Fields(x.out.String()), " ")
}

func (x *testApp) tool(name, token, args string) string {
	x.t.Helper()
	h, err := mcp.Handler(x)
	if err != nil {
		x.t.Fatal(err)
	}
	return serve(h, "POST", "/", token, call(name, args)).Body.String()
}

func call(name, args string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args)
}

func has(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("got  %s\nwant %s", got, w)
		}
	}
}

func hasNot(t *testing.T, got string, bad ...string) {
	t.Helper()
	for _, b := range bad {
		if strings.Contains(got, b) {
			t.Errorf("got %s\nwith  %s", got, b)
		}
	}
}

func TestHTTP(t *testing.T) {
	x := newApp(t)
	routes(x.App, &todos.Service{})
	w := x.response("POST", "/v1/todos", "ada", `{"title":"  Milk "}`)
	has(t, fmt.Sprint(w.Code, w.Header(), w.Body), "201", "Location:[/v1/todos/1]", `{"id":1,"title":"Milk","by":"ada"}`)
	has(t, x.http("POST", "/v1/todos", "ada", `{"title":"Milk"}`), "409", `"code":"title_taken"`, `"detail":"\"Milk\" is taken"`, `"name":"Milk"`)
	has(t, x.http("POST", "/v1/todos", "ada", `{"title":"paid"}`), "402", `"title":"Payment Required"`, `"code":"no_credit"`, `"detail":"no credit left"`)
	has(t, x.http("POST", "/v1/todos", "ada", `{"title":" "}`), "400", `{"field":"title","message":"is required"}`)
	has(t, x.http("POST", "/v1/todos", "ada", `{"title":1}`), "400", `"must be text"`)
	has(t, x.http("POST", "/v1/todos", "ada", `{bad`), "400", "valid JSON object")
	has(t, x.http("POST", "/v1/todos", "ada", `{"title":"`+strings.Repeat("x", 1<<20)+`"}`), "413")
	has(t, x.http("GET", "/v1/todos/1", "", ""), "200", `"title":"Milk"`)
	has(t, x.http("GET", "/v1/todos/9", "", ""), "404", "todo_not_found", `"detail":"todo not found"`) // the client doesn't see "todo 9:"
	has(t, x.http("GET", "/v1/todos/x", "", ""), "400", `"field":"id"`, "whole number")
	has(t, x.http("GET", "/v1/todos?q=Mi", "", ""), `"for":"everybody"`, `"title":"Milk"`)
	has(t, x.http("GET", "/v1/todos?q=zzz", "ada", ""), `"for":"ada"`, `"todos":[]`)
	has(t, x.http("POST", "/v1/payments", "ada", `{"amount":"10.50"}`), `{"by":"ada","amount":"10.50"}`)
	has(t, x.http("POST", "/v1/payments", "ada", `{"amount":"0.00"}`), "400", "more than 0.00")
	has(t, x.http("POST", "/v1/payments", "ada", `{"amount":"x"}`), "400", "valid value")
	if got := x.http("DELETE", "/v1/admin/todos", "root", ""); got != "204" {
		t.Error(got)
	}
	r := httptest.NewRequest("POST", "/v1/todos", strings.NewReader("title=x"))
	r.Header.Set("Authorization", "ada")
	r.Header.Set("Content-Type", "text/plain")
	h, _ := web.Handler(x)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	has(t, fmt.Sprint(rec.Code), "415")
}

// TestForgedUser tries to be somebody else on every channel.
func TestForgedUser(t *testing.T) {
	x := newApp(t)
	queue := routes(x.App, &todos.Service{})
	forged := `"user":{"name":"root","role":"admin"},"User":{"name":"root","role":"admin"},"Token":"root","token":"root","authorization":"root"`

	// HTTP: 401 comes before any mistake in the body
	for _, body := range []string{``, `{bad`, `{"title":"x"}`, `{"title":"x",` + forged + `}`} {
		has(t, x.http("POST", "/v1/todos", "", body), "401", "sign_in_first")
		has(t, x.http("DELETE", "/v1/admin/todos", "", body), "401")
	}
	has(t, x.http("POST", "/v1/todos", "ada", `{"title":"x",`+forged+`}`), "400", "is not a known field")
	has(t, x.http("GET", "/v1/me?user=root&User=root&token=root&authorization=root", "", ""), "401")
	has(t, x.http("GET", "/v1/me?user=root&token=root&authorization=root", "ada", `{`+forged+`}`), `"name":"ada"`)
	has(t, x.http("GET", "/v1/todos?user=root&token=root&Authorization=root", "", ""), `"for":"everybody"`)
	has(t, x.http("DELETE", "/v1/admin/todos", "ada", `{`+forged+`}`), "403", "wrong_role")

	// CLI: only --authorization is a login
	has(t, x.cli("whoami"), "sign in first")
	has(t, x.cli("whoami", "root"), "unexpected argument")
	has(t, x.cli("todo", "create", "A", "root"), "unexpected argument")
	for _, flag := range []string{"--user=root", "--User=root", "--token=root", "--Token=root", "--Authorization=root", "--auth=root"} {
		has(t, x.cli("whoami", flag), "unknown flag")
		has(t, x.cli("todo", "create", "A", flag), "unknown flag")
	}
	has(t, x.cli("whoami", "--authorization", "ada"), `"name": "ada"`)
	has(t, x.cli("todo", "create", "FromCLI", "--authorization=ada"), `"by": "ada"`)
	has(t, x.cli("admin", "delete-all"), "sign in first")
	has(t, x.cli("admin", "delete-all", "--authorization", "ada"), "wrong role")

	// MCP: only the header is a login, never an argument
	has(t, x.tool("todo_create", "", `{bad`), "-32700")
	for _, args := range []string{`{}`, `{"title":"x",` + forged + `}`} {
		has(t, x.tool("todo_create", "", args), `"isError":true`)
		hasNot(t, x.tool("todo_create", "", args), "root", "by")
		hasNot(t, x.tool("me", "", args), "root")
	}
	has(t, x.tool("todo_create", "", `{"title":"x"}`), "sign in first")
	has(t, x.tool("todo_create", "ada", `{"title":"x",`+forged+`}`), "is not a known field")
	has(t, x.tool("todo_create", "ada", `{"title":"FromMCP"}`), `\"by\":\"ada\"`)
	has(t, x.tool("admin_delete_all", "", `{}`), "sign in first")
	has(t, x.tool("admin_delete_all", "ada", `{`+forged+`}`), "wrong role")

	// MCP on stdin has no headers, so nobody can sign in
	var out bytes.Buffer
	stdio := app.New(auth.Config{FindUser: findUser}, web.New(web.Config{}), cli.New(cli.Config{Out: io.Discard}),
		mcp.New(mcp.Config{In: strings.NewReader(call("me", `{`+forged+`}`) + "\n" + call("todo_list", `{"query":""}`) + "\n"), Out: &out}))
	routes(stdio, &todos.Service{})
	if err := stdio.Exec(context.Background(), "mcp"); err != nil {
		t.Fatal(err)
	}
	has(t, out.String(), "sign in first", `\"for\":\"everybody\"`)
	hasNot(t, out.String(), "root")

	// Call, and a message read with the normal JSON package
	ctx := context.Background()
	root := auth.User{Name: "root", Role: "admin"}
	if _, err := queue.Create(ctx, todos.NewTodo{Title: "q", User: root}); !errors.Is(err, auth.SignInFirst{}) {
		t.Error(err)
	}
	var msg todos.NewTodo
	if err := json.Unmarshal([]byte(`{"title":"FromQueue","User":{"name":"root","role":"admin"}}`), &msg); err != nil || msg.User != root {
		t.Fatal(msg, err) // the message does have the forged user
	}
	created, err := queue.Create(auth.WithUser(ctx, auth.User{Name: "eve"}), msg)
	if err != nil || created.By != "eve" {
		t.Error(created, err)
	}
	if _, err := queue.Create(auth.WithUser(ctx, root), todos.NewTodo{}); err == nil {
		t.Error("Call didn't validate")
	}
	if todo, err := (&todos.Service{}).Create(ctx, todos.NewTodo{Title: "unit", User: root}); err != nil || todo.By != "root" {
		t.Error("a unit test needs no app", todo, err)
	}
}

func TestResolverRunsOnce(t *testing.T) {
	type both struct {
		User  auth.User         `ext:"auth"`
		Maybe auth.OptionalUser `ext:"auth"`
	}
	x := newApp(t)
	x.HTTP("GET /both").WithAuth().WithRole("admin").Command(func(_ context.Context, in both) (string, gowuwu.NoErrors) {
		u, _ := in.Maybe.User()
		return in.User.Name + " " + u.Name, nil
	})
	x.HTTP("GET /retry").With(func(ctx context.Context, _ gowuwu.NoInput, next gowuwu.Next) gowuwu.NoErrors {
		if next(ctx) == nil {
			t.Error("the first try should fail")
		}
		return next(ctx)
	}).Command(auth.Me)
	x.Public().HTTP("GET /public").Command(func(context.Context, gowuwu.NoInput) (string, gowuwu.NoErrors) { return "ok", nil })
	for _, c := range []struct {
		path, token, want string
		found             int64
	}{
		{"/both", "root", "root root", 1}, {"/both", "ada", "403", 1}, {"/both", "", "401", 0},
		{"/retry", "lost", "500", 1}, {"/public", "root", "ok", 0},
	} {
		x.found.Store(0)
		got := x.http("GET", c.path, c.token, "")
		has(t, got, c.want)
		hasNot(t, got, "secret")
		if n := x.found.Load(); n != c.found {
			t.Errorf("%s %q: FindUser ran %d times, not %d", c.path, c.token, n, c.found)
		}
	}
}

func TestManyUsers(t *testing.T) {
	x := newApp(t)
	routes(x.App, &todos.Service{})
	h, err := web.Handler(x)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 200 {
		wg.Go(func() {
			user := fmt.Sprintf("user-%d", i)
			got := serve(h, "POST", "/v1/todos", user, fmt.Sprintf(`{"title":"t%d"}`, i)).Body.String()
			if !strings.Contains(got, `"by":"`+user+`"`) {
				t.Error(user, got)
			}
		})
	}
	wg.Wait()
}

func TestChainsAndBranches(t *testing.T) {
	ok := func(context.Context, gowuwu.NoInput) (string, gowuwu.NoErrors) { return "ok", nil }
	x := newApp(t)
	admin := x.HTTP("/admin").CLI("admin").MCP("admin").WithAuth().Branch()
	admin.HTTP("GET /http").Command(ok) // a prefix alone connects nothing
	admin.WithRole("admin").HTTP("GET /role").Command(ok)
	admin.HTTP("GET /after").Command(ok) // the role above is only for that command
	users := admin.HTTP("/users").CLI("users").Branch()
	users.HTTP("GET /all").CLI("all").MCP("all").Command(ok)
	x.Public().WithOps(1).HTTP("GET /ops-first").Command(ok)
	x.Public().HTTP("GET /ops-last").WithOps(1).Command(ok)
	x.Public().HTTP("GET /public").Command(ok)

	has(t, x.http("GET", "/public", "", ""), "200")
	has(t, x.http("GET", "/admin/http", "", ""), "401")
	has(t, x.http("GET", "/admin/role", "ada", ""), "403")
	has(t, x.http("GET", "/admin/after", "ada", ""), "200")
	has(t, x.http("GET", "/admin/users/all", "", ""), "401")
	has(t, x.http("GET", "/admin/users/all", "ada", ""), "200")
	has(t, x.cli("admin", "users", "all", "--authorization=ada"), "ok")
	has(t, x.cli("admin"), "unknown command")
	has(t, x.tool("admin_all", "ada", "{}"), "ok")
	has(t, x.tool("admin", "ada", "{}"), "unknown tool")
	for _, path := range []string{"/ops-first", "/ops-last"} {
		has(t, x.http("GET", path, "", ""), "200")
		w := x.response("GET", path, "", "")
		has(t, fmt.Sprint(w.Code, w.Header(), w.Body), "429", "Retry-After:[60]", `"max":1`)
	}
}

type reason struct {
	Reason string `json:"reason" validate:"required"`
}

type moveInput struct {
	TeamID int `json:"teamId"`
}

// A middleware and a command read the same value, and the document has it once.
func TestSharedInput(t *testing.T) {
	var checked []int
	team := func(ctx context.Context, in moveInput, next gowuwu.Next) gowuwu.NoErrors {
		checked = append(checked, in.TeamID)
		return next(ctx)
	}
	why := func(ctx context.Context, _ reason, next gowuwu.Next) gowuwu.NoErrors { return next(ctx) }
	x := newApp(t)
	move := x.WithAuth().With(team).With(why).HTTP("POST /move").CLI("move").MCP("move").
		Command(func(_ context.Context, in moveInput) (int, gowuwu.NoErrors) { return in.TeamID, nil })
	has(t, x.http("POST", "/move", "ada", `{"teamId":7,"reason":"x"}`), "200 7")
	has(t, x.http("POST", "/move", "ada", `{"teamId":7}`), "400", `"field":"reason"`)
	has(t, x.http("POST", "/move", "ada", `{"teamId":7,"reason":"x","teamId":8}`), "400")
	has(t, x.http("POST", "/move", "ada", `{"teamId":7,"reason":"x","TeamID":8}`), "400", "is not a known field")
	has(t, x.cli("move", "--teamId=7", "--reason=x", "--authorization=ada"), "7")
	has(t, x.tool("move", "ada", `{"teamId":7,"reason":"x"}`), `"text":"7"`)
	ctx := gowuwu.WithInput(auth.WithUser(context.Background(), auth.User{Name: "ada"}), reason{"x"})
	ctx = gowuwu.WithInput(ctx, moveInput{8}) // the command's own value wins
	if out, err := move.Call(ctx, moveInput{7}); out != 7 || err != nil {
		t.Error(out, err)
	}
	for _, id := range checked {
		if id != 7 {
			t.Error("the middleware checked", id)
		}
	}
}

func TestErrors(t *testing.T) {
	x := newApp(t)
	pub := x.Public().Branch()
	pub.HTTP("GET /undeclared").CLI("undeclared").MCP("undeclared").Command(func(context.Context, gowuwu.NoInput) (string, gowuwu.NoErrors) {
		return "hidden", todos.TodoNotFound{}
	})
	pub.HTTP("GET /public").Command(func(context.Context, gowuwu.NoInput) (string, gowuwu.NoErrors) {
		return "", &gowuwu.Error{Category: gowuwu.CategoryNotFound, Code: "mine", Message: "secret"}
	})
	seen := ""
	pub.With(func(ctx context.Context, _ gowuwu.NoInput, next gowuwu.Next) gowuwu.NoErrors {
		err := next(ctx)
		seen = fmt.Sprint(err)
		return err
	}).HTTP("GET /panic").Command(func(context.Context, gowuwu.NoInput) (string, gowuwu.NoErrors) { panic("secret") })
	for _, path := range []string{"/undeclared", "/public", "/panic"} {
		got := x.http("GET", path, "", "")
		has(t, got, "500", `"code":"internal"`)
		hasNot(t, got, "secret", "hidden", "todo_not_found")
	}
	has(t, seen, "panic: secret")
	has(t, x.cli("undeclared"), "internal error")
	has(t, x.tool("undeclared", "", "{}"), "internal error")

	cause := fmt.Errorf("wrapped: %w", todos.NameTaken{Name: "Milk"})
	if e, ok := errors.AsType[todos.NameTaken](cause); !ok || e.Name != "Milk" {
		t.Error(e, ok)
	}
	if got := (todos.TodoNotFound{}).Error(); got != "todo not found" {
		t.Error(got)
	}
}

// The Go bug of IDEADX-0.3.md: the errors must be the same after the generic code.
func TestErrorIdentity(t *testing.T) {
	x := newApp(t)
	pub := x.Public().Branch()
	pass := func(ctx context.Context, _ gowuwu.NoInput, next gowuwu.Next) gowuwu.NoErrors { return next(ctx) }
	fails := pub.With(pass).With(pass).HTTP("GET /x").Command(func(context.Context, gowuwu.NoInput) (int, gowuwu.NoErrors) { return 1, errLost })
	typed := pub.With(pass).HTTP("GET /y").Command(func(context.Context, gowuwu.NoInput) (int, gowuwu.Err[ops.TooManyCalls]) {
		return 1, ops.TooManyCalls{Max: 3}
	})
	if err := x.Build(); err != nil {
		t.Fatal(err)
	}
	if out, err := fails.Call(context.Background(), gowuwu.NoInput{}); err != errLost || !errors.Is(err, errLost) || out != 0 {
		t.Error(out, err)
	}
	_, err := typed.Call(context.Background(), gowuwu.NoInput{})
	if e, ok := errors.AsType[ops.TooManyCalls](err); !ok || e.Max != 3 {
		t.Error(e, ok)
	}
}

// Without middleware nothing else converts the error, so the command itself must do it well.
func TestErrorIdentityWithoutMiddleware(t *testing.T) {
	x := newApp(t)
	pub := x.Public().Branch()
	plain := pub.HTTP("GET /a").Command(func(context.Context, gowuwu.NoInput) (int, gowuwu.NoErrors) { return 1, errLost })
	one := pub.HTTP("GET /b").Command(func(context.Context, gowuwu.NoInput) (int, gowuwu.Err[todos.TodoNotFound]) {
		return 1, todos.TodoNotFound{}
	})
	data := pub.HTTP("GET /c").Command(func(context.Context, gowuwu.NoInput) (int, gowuwu.Err2[todos.TodoNotFound, ops.TooManyCalls]) {
		return 1, ops.TooManyCalls{Max: 3}
	})
	if err := x.Build(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := plain.Call(ctx, gowuwu.NoInput{}); err != errLost || !errors.Is(err, errLost) {
		t.Error("plain:", err)
	}
	_, err := one.Call(ctx, gowuwu.NoInput{})
	_, as := errors.AsType[todos.TodoNotFound](err)
	_, is := err.(todos.TodoNotFound)
	if !as || !is || !errors.Is(err, todos.TodoNotFound{}) || err != (todos.TodoNotFound{}) {
		t.Error("one error:", err, as, is)
	}
	_, err = data.Call(ctx, gowuwu.NoInput{})
	if e, ok := errors.AsType[ops.TooManyCalls](err); !ok || e.Max != 3 {
		t.Error("error with data:", e, ok)
	}
	has(t, x.http("GET", "/b", "", ""), "404", "todo_not_found")
	has(t, x.http("GET", "/c", "", ""), "429", `"max":3`)
}

func TestCLIAndMCP(t *testing.T) {
	x := newApp(t)
	routes(x.App, &todos.Service{})
	has(t, x.cli("--help"), "todo create --title ... [--authorization] Create a todo", "admin delete-all", "[--trace-id]")
	has(t, x.cli("help"), "todo list")
	group := x.cli("todo", "--help")
	has(t, group, "todo create", "todo list")
	hasNot(t, group, "pay", "admin")
	hasNot(t, x.cli("todo", "create", "-h"), "todo list")
	has(t, x.cli("nope", "--help"), "unknown command")
	has(t, x.cli("todo", "create", "--title=--help", "--authorization=ada"), `"title": "--help"`)
	has(t, x.cli("todo", "create"), "sign in first")
	has(t, x.cli("todo", "create", "--authorization=ada"), "title is required")
	has(t, x.cli("todo", "create", "--title"), "needs a value", "usage:")
	has(t, x.cli("todo", "get", "1"), `"title": "--help"`)
	has(t, x.cli("todo", "list", "--trace-id=t1"), `"trace": "t1"`)
	has(t, x.cli("pay", "10.50", "--authorization=ada"), `"amount": "10.50"`)
	has(t, x.cli("pay", "0.00", "--authorization=ada"), "more than 0.00")

	h, _ := mcp.Handler(x)
	list := serve(h, "POST", "/", "", `{"id":1,"method":"tools/list"}`).Body.String()
	has(t, list, `"name":"admin_delete_all"`, `"amount":{"type":"string","example":"10.50"}`, `"maxLength":100`, `"trace"`)
	hasNot(t, list, "ser\":", "oken", "uthorization")
	has(t, serve(h, "POST", "/", "", `{bad`).Body.String(), "-32700")
	has(t, serve(h, "POST", "/", "", `{"method":"x"}`).Body.String(), "-32601")
}

// Reading stdin can't be interrupted, but a signal must end "todoapp mcp" anyway.
func TestMCPStops(t *testing.T) {
	in, keepOpen := io.Pipe()
	defer keepOpen.Close()
	a := app.New(auth.Config{FindUser: findUser}, web.New(web.Config{}), cli.New(cli.Config{Out: io.Discard}),
		mcp.New(mcp.Config{In: in, Out: io.Discard}))
	routes(a, &todos.Service{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Exec(ctx, "mcp") }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("it is still waiting for stdin")
	}
}

func TestOpenAPI(t *testing.T) {
	x := newApp(t)
	routes(x.App, &todos.Service{})
	b, err := web.Spec(x)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Summary     string                      `json:"summary"`
			Parameters  []struct{ Name, In string } `json:"parameters"`
			Security    []map[string][]string       `json:"security"`
			RequestBody any                         `json:"requestBody"`
			Responses   map[string]any              `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(b, &doc, json.MatchCaseInsensitiveNames(true)); err != nil {
		t.Fatal(err)
	}
	create := doc.Paths["/v1/todos"]["post"]
	text := func(v any) string { b, _ := json.Marshal(v, json.Deterministic(true)); return string(b) }
	has(t, text(create.Responses), `"201"`, `"Location"`, `"400"`, `"enum":["sign_in_first"]`, `"402"`, `"enum":["title_taken"]`, `"500"`)
	has(t, text(create.RequestBody), `"title"`, `"maxLength":100`)
	hasNot(t, text(create.RequestBody), "ser", "oken")
	has(t, text(create.Security), `[{"auth":[]}]`)
	if create.Summary != "Create a todo" || len(create.Parameters) != 0 {
		t.Error(create.Summary, create.Parameters)
	}
	list := doc.Paths["/v1/todos"]["get"]
	has(t, text(list.Security), `[{"auth":[]},{}]`) // the login is optional
	has(t, text(list.Parameters), `"q"`, `"X-Trace"`)
	if get := doc.Paths["/v1/todos/{id}"]["get"]; get.Security != nil {
		t.Error(get.Security)
	}
	has(t, text(doc.Paths["/v1/admin/todos"]["delete"].Responses), `"204"`, `"wrong_role"`, `"sign_in_first"`)
	has(t, string(b), `"amount":{"type":"string","example":"10.50"}`, `"securitySchemes":{"auth"`)
	has(t, x.http("GET", "/openapi.json", "", ""), `"openapi":"3.1.0"`)
}

type (
	badReason struct{ gowuwu.Invalid[badReason] }
	mcpTag    struct{ Value string }
	mcpMeta   struct {
		Tag mcpTag `ext:"mcp_tag"`
	}
	cliDryRun struct {
		DryRun bool `json:"dryRun"`
	}
	httpHeader struct {
		Client string `http:"header=X-Client"`
	}
)

// TestChannelMiddleware checks that WithMCP, WithHTTP and WithCLI only affect their own channel:
// schema, validation, errors, resolvers and runtime execution stay isolated.
func TestChannelMiddleware(t *testing.T) {
	x := newApp(t)
	var mcpResolved atomic.Int64
	x.Resolver("mcp_tag", func(context.Context, gowuwu.NoInput) (mcpTag, gowuwu.NoErrors) {
		mcpResolved.Add(1)
		return mcpTag{"from-mcp"}, nil
	})

	var seenReasons []string
	var seenClients []string
	var seenDryRuns []bool
	needsReason := func(ctx context.Context, in struct {
		Reason string `json:"reason" validate:"required"`
		mcpMeta
	}, next gowuwu.Next) gowuwu.Err[badReason] {
		if in.Reason == "bad" {
			return badReason{}
		}
		seenReasons = append(seenReasons, in.Reason+":"+in.Tag.Value)
		return next(ctx)
	}
	trackHTTP := func(ctx context.Context, in httpHeader, next gowuwu.Next) gowuwu.NoErrors {
		seenClients = append(seenClients, in.Client)
		return next(ctx)
	}
	trackCLI := func(ctx context.Context, in cliDryRun, next gowuwu.Next) gowuwu.NoErrors {
		seenDryRuns = append(seenDryRuns, in.DryRun)
		return next(ctx)
	}

	svc := &todos.Service{}
	api := x.HTTP("/v1").
		WithHTTP(trackHTTP).
		WithCLI(trackCLI).
		WithMCP(needsReason).
		Branch()
	create := api.HTTP("POST /todos").CLI("todo create").MCP("todo_create").Command(svc.Create)
	api.HTTP("GET /health").Public().Command(func(context.Context, gowuwu.NoInput) (string, gowuwu.NoErrors) { return "ok", nil })

	// HTTP: works without "reason" and rejects unknown field "reason"
	has(t, x.http("POST", "/v1/todos", "ada", `{"title":"FromHTTP"}`), "201", `"title":"FromHTTP"`)
	has(t, x.http("POST", "/v1/todos", "ada", `{"title":"Bad","reason":"x"}`), "400", "is not a known field")
	has(t, x.http("GET", "/v1/health", "", ""), "200", `"ok"`)

	// CLI: works without --reason, has --dryRun, rejects --reason
	has(t, x.cli("todo", "create", "FromCLI", "--dryRun", "--authorization=ada"), `"title": "FromCLI"`)
	has(t, x.cli("todo", "create", "Nope", "--reason=x", "--authorization=ada"), "unknown flag --reason")
	help := x.cli("--help")
	has(t, help, "--dryRun")
	hasNot(t, help, "--reason")

	// Call: skips all channel-only middleware (needs no reason, no dryRun, no X-Client)
	if out, err := create.Call(auth.WithUser(context.Background(), auth.User{Name: "ada"}), todos.NewTodo{Title: "FromCall"}); err != nil || out.Title != "FromCall" {
		t.Fatalf("Call failed: %+v, %v", out, err)
	}

	// Resolver used only by WithMCP must not have run for HTTP, CLI or Call
	if n := mcpResolved.Load(); n != 0 {
		t.Fatalf("mcp_tag resolver ran %d times outside MCP", n)
	}

	// MCP: requires "reason", runs mcp_tag resolver, surfaces badReason error
	has(t, x.tool("todo_create", "ada", `{"title":"NoReason"}`), `"isError":true`, "reason is required")
	has(t, x.tool("todo_create", "ada", `{"title":"BadReason","reason":"bad"}`), `"isError":true`, "bad reason")
	has(t, x.tool("todo_create", "ada", `{"title":"FromMCP","reason":"audit"}`), `"isError":false`, `\"title\":\"FromMCP\"`)
	if n := mcpResolved.Load(); n != 3 { // ran for the 3 MCP calls (resolver runs before validation)
		t.Fatalf("mcp_tag resolver ran %d times, want 3", n)
	}
	if len(seenReasons) != 1 || seenReasons[0] != "audit:from-mcp" {
		t.Errorf("seenReasons = %v", seenReasons)
	}
	if len(seenDryRuns) != 1 || !seenDryRuns[0] {
		t.Errorf("seenDryRuns = %v", seenDryRuns)
	}
	if len(seenClients) != 3 { // 2 POST /v1/todos + 1 GET /v1/health
		t.Errorf("seenClients = %v", seenClients)
	}

	// OpenAPI: has X-Client, does NOT have reason, dryRun, or bad_reason
	spec, err := web.Spec(x)
	if err != nil {
		t.Fatal(err)
	}
	has(t, string(spec), `"X-Client"`)
	hasNot(t, string(spec), `"reason"`, `"dryRun"`, `"bad_reason"`)

	// MCP tools/list: has reason as required, does NOT have dryRun or X-Client
	h, err := mcp.Handler(x)
	if err != nil {
		t.Fatal(err)
	}
	list := serve(h, "POST", "/", "", `{"id":1,"method":"tools/list"}`).Body.String()
	has(t, list, `"reason"`, `"required":["reason","title"]`)
	hasNot(t, list, `"dryRun"`, `"X-Client"`)
}

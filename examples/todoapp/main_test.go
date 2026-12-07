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
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/examples/todoapp/app"
	"github.com/go-origo/origo/examples/todoapp/auth"
	"github.com/go-origo/origo/examples/todoapp/ops"
	"github.com/go-origo/origo/examples/todoapp/todos"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

func init() { slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil))) }

var errLost = errors.New("secret: the db is lost")

type testApp struct {
	*app.App
	t     *testing.T
	out   *bytes.Buffer
	found *atomic.Int64
}

func newTestApp(t *testing.T) *testApp {
	t.Helper()
	x := &testApp{t: t, out: &bytes.Buffer{}, found: &atomic.Int64{}}
	x.App = app.New(
		auth.Config{FindUser: func(ctx context.Context, token string) (auth.User, error) {
			x.found.Add(1)
			if token == "lost" {
				return auth.User{}, errLost
			}
			if strings.HasPrefix(token, "user-") { // TestManyUsers
				return auth.User{Name: token}, nil
			}
			return findUser(ctx, token)
		}},
		web.New(web.Config{Title: "Todos", Version: "test"}),
		cli.New(cli.Config{Out: x.out}),
		mcp.New(mcp.Config{Path: "/mcp", Name: "todoapp", Version: "test"}),
		cron.New(cron.Config{}),
		ws.New(ws.Config{}),
	)
	return x
}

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
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		r.Header.Set("Authorization", token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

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
	x := newTestApp(t)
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
	has(t, x.http("GET", "/v1/todos/9", "", ""), "404", "todo_not_found", `"detail":"todo not found"`)
	has(t, x.http("GET", "/v1/todos/x", "", ""), "400", `"field":"id"`, "whole number")
	has(t, x.http("GET", "/v1/todos?q=Mi", "", ""), `"for":"everybody"`, `"title":"Milk"`)
	has(t, x.http("GET", "/v1/todos?q=zzz", "ada", ""), `"for":"ada"`, `"todos":[]`)
	has(t, x.http("POST", "/v1/payments", "ada", `{"amount":"10.50"}`), `{"by":"ada","amount":"10.50"}`)
	has(t, x.http("POST", "/v1/payments", "ada", `{"amount":"0.00"}`), "400", "more than 0.00")
	has(t, x.http("POST", "/v1/payments", "ada", `{"amount":"x"}`), "400", "valid value")

	exp := x.response("GET", "/v1/todos/export", "", "")
	has(t, fmt.Sprint(exp.Code, exp.Header().Get("Content-Type"), exp.Body.String()), "200", "text/csv", "1,Milk,ada")
	has(t, x.http("POST", "/v1/todos", "ada", `{"title":"=HYPERLINK(\"x\")"}`), "201")
	has(t, x.response("GET", "/v1/todos/export", "", "").Body.String(), `"'=HYPERLINK(""x"")",ada`) // no formula

	sess := x.response("POST", "/v1/session", "ada", "")
	cookies := sess.Result().Cookies()
	if sess.Code != 200 || len(cookies) != 1 || cookies[0].Name != "todo_sid" || cookies[0].Value != "sid:ada" {
		t.Fatalf("session cookie = %d, %+v", sess.Code, cookies)
	}
	h, _ := web.Handler(x)
	req := httptest.NewRequest("GET", "/v1/session", nil)
	req.AddCookie(cookies[0])
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	has(t, rec.Body.String(), `"sid:ada"`)

	has(t, x.http("POST", "/v1/windows", "ada", `{"start":"5s","end":"15s"}`), "200", `"span":"10s"`, `"by":"ada"`)
	has(t, x.http("POST", "/v1/windows", "ada", `{"start":"10s","end":"5s"}`), "400", `"field":"end"`, "must be after start")
	has(t, x.http("POST", "/v1/todos/clone", "ada", `{"title":"Bread"}`), "201", `"title":"Bread-copy"`, `"by":"ada"`)
	has(t, serve(h, "POST", "/mcp", "ada", call("todo_list", `{"query":"Bread"}`)).Body.String(), "Bread-copy")

	if got := x.http("DELETE", "/v1/admin/todos", "root", ""); got != "204" {
		t.Error(got)
	}
	r := httptest.NewRequest("POST", "/v1/todos", strings.NewReader("title=x"))
	r.Header.Set("Authorization", "ada")
	r.Header.Set("Content-Type", "text/plain")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	has(t, fmt.Sprint(rec.Code), "415")
}

func TestForgedUser(t *testing.T) {
	x := newTestApp(t)
	queue := routes(x.App, &todos.Service{})
	forged := `"user":{"name":"root","role":"admin"},"User":{"name":"root","role":"admin"},"Token":"root","token":"root","authorization":"root"`

	for _, body := range []string{``, `{bad`, `{"title":"x"}`, `{"title":"x",` + forged + `}`} {
		has(t, x.http("POST", "/v1/todos", "", body), "401", "sign_in_first")
		has(t, x.http("DELETE", "/v1/admin/todos", "", body), "401")
	}
	has(t, x.http("POST", "/v1/todos", "ada", `{"title":"x",`+forged+`}`), "400", "is not a known field")
	has(t, x.http("GET", "/v1/me?user=root&User=root&token=root&authorization=root", "", ""), "401")
	has(t, x.http("GET", "/v1/me?user=root&token=root&authorization=root", "ada", `{`+forged+`}`), `"name":"ada"`)
	has(t, x.http("GET", "/v1/todos?user=root&token=root&Authorization=root", "", ""), `"for":"everybody"`)
	has(t, x.http("DELETE", "/v1/admin/todos", "ada", `{`+forged+`}`), "403", "wrong_role")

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

	var out bytes.Buffer
	stdio := app.New(
		auth.Config{FindUser: findUser},
		web.New(web.Config{}),
		cli.New(cli.Config{Out: io.Discard}),
		mcp.New(mcp.Config{In: strings.NewReader(call("me", `{`+forged+`}`) + "\n" + call("todo_list", `{"query":""}`) + "\n"), Out: &out}),
		cron.New(cron.Config{}),
		ws.New(ws.Config{}),
	)
	routes(stdio, &todos.Service{})
	if err := stdio.Exec(context.Background(), "mcp"); err != nil {
		t.Fatal(err)
	}
	has(t, out.String(), "sign in first", `\"for\":\"everybody\"`)
	hasNot(t, out.String(), "root")

	ctx := context.Background()
	root := auth.User{Name: "root", Role: "admin"}
	if _, err := queue.Create(ctx, todos.NewTodo{Title: "q", User: root}); !errors.Is(err, auth.SignInFirst{}) {
		t.Error(err)
	}
	var msg todos.NewTodo
	if err := json.Unmarshal([]byte(`{"title":"FromQueue","User":{"name":"root","role":"admin"}}`), &msg); err != nil || msg.User != root {
		t.Fatal(msg, err)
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
	x := newTestApp(t)
	x.HTTP("GET /both").WithAuth().WithRole("admin").Command(func(_ context.Context, in both) (string, core.NoErrors) {
		u, _ := in.Maybe.User()
		return in.User.Name + " " + u.Name, nil
	})
	x.HTTP("GET /retry").With(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		if next(ctx) == nil {
			t.Error("the first try should fail")
		}
		return next(ctx)
	}).Command(auth.Me)
	x.Public().HTTP("GET /public").Command(func(context.Context, core.NoInput) (string, core.NoErrors) { return "ok", nil })
	for _, c := range []struct {
		path, token, want string
		found             int64
	}{
		{"/both", "root", "root root", 1}, {"/both", "ada", "403", 1}, {"/both", "", "401", 0},
		{"/retry", "lost", "500", 2}, {"/public", "root", "ok", 0},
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
	x := newTestApp(t)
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
	ok := func(context.Context, core.NoInput) (string, core.NoErrors) { return "ok", nil }
	x := newTestApp(t)
	admin := x.HTTP("/admin").CLI("admin").MCP("admin").WithAuth().Branch()
	admin.HTTP("GET /http").Command(ok)
	admin.WithRole("admin").HTTP("GET /role").Command(ok)
	admin.HTTP("GET /after").Command(ok)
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

func TestSharedInput(t *testing.T) {
	var checked []int
	team := func(ctx context.Context, in moveInput, next core.Next) core.NoErrors {
		checked = append(checked, in.TeamID)
		return next(ctx)
	}
	why := func(ctx context.Context, _ reason, next core.Next) core.NoErrors { return next(ctx) }
	x := newTestApp(t)
	move := x.WithAuth().With(team).With(why).HTTP("POST /move").CLI("move").MCP("move").
		Command(func(_ context.Context, in moveInput) (int, core.NoErrors) { return in.TeamID, nil })
	has(t, x.http("POST", "/move", "ada", `{"teamId":7,"reason":"x"}`), "200 7")
	has(t, x.http("POST", "/move", "ada", `{"teamId":7}`), "400", `"field":"reason"`)
	has(t, x.http("POST", "/move", "ada", `{"teamId":7,"reason":"x","teamId":8}`), "400")
	has(t, x.http("POST", "/move", "ada", `{"teamId":7,"reason":"x","TeamID":8}`), "400", "is not a known field")
	has(t, x.cli("move", "--teamId=7", "--reason=x", "--authorization=ada"), "7")
	has(t, x.tool("move", "ada", `{"teamId":7,"reason":"x"}`), `"text":"7"`)
	ctx := core.WithInput(auth.WithUser(context.Background(), auth.User{Name: "ada"}), reason{"x"})
	ctx = core.WithInput(ctx, moveInput{8})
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
	x := newTestApp(t)
	pub := x.Public().Branch()
	pub.HTTP("GET /undeclared").CLI("undeclared").MCP("undeclared").Command(func(context.Context, core.NoInput) (string, core.NoErrors) {
		return "hidden", todos.TodoNotFound{}
	})
	pub.HTTP("GET /public").Command(func(context.Context, core.NoInput) (string, core.NoErrors) {
		return "", &core.Error{Category: core.CategoryNotFound, Code: "mine", Message: "secret"}
	})
	seen := ""
	pub.With(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		err := next(ctx)
		seen = fmt.Sprint(err)
		return err
	}).HTTP("GET /panic").Command(func(context.Context, core.NoInput) (string, core.NoErrors) { panic("secret") })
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

func TestErrorIdentity(t *testing.T) {
	x := newTestApp(t)
	pub := x.Public().Branch()
	pass := func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors { return next(ctx) }
	failCmd := pub.With(pass).With(pass).HTTP("GET /x").Command(func(context.Context, core.NoInput) (int, core.NoErrors) { return 1, errLost })
	typed := pub.With(pass).HTTP("GET /y").Command(func(context.Context, core.NoInput) (int, core.Err[ops.TooManyCalls]) {
		return 1, ops.TooManyCalls{Max: 3}
	})
	if err := x.Build(); err != nil {
		t.Fatal(err)
	}
	if out, err := failCmd.Call(context.Background(), core.NoInput{}); err != errLost || !errors.Is(err, errLost) || out != 0 {
		t.Error(out, err)
	}
	_, err := typed.Call(context.Background(), core.NoInput{})
	if e, ok := errors.AsType[ops.TooManyCalls](err); !ok || e.Max != 3 {
		t.Error(e, ok)
	}
}

func TestErrorIdentityWithoutMiddleware(t *testing.T) {
	x := newTestApp(t)
	pub := x.Public().Branch()
	plain := pub.HTTP("GET /a").Command(func(context.Context, core.NoInput) (int, core.NoErrors) { return 1, errLost })
	one := pub.HTTP("GET /b").Command(func(context.Context, core.NoInput) (int, core.Err[todos.TodoNotFound]) {
		return 1, todos.TodoNotFound{}
	})
	data := pub.HTTP("GET /c").Command(func(context.Context, core.NoInput) (int, core.Err2[todos.TodoNotFound, ops.TooManyCalls]) {
		return 1, ops.TooManyCalls{Max: 3}
	})
	if err := x.Build(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := plain.Call(ctx, core.NoInput{}); err != errLost || !errors.Is(err, errLost) {
		t.Error("plain:", err)
	}
	_, err := one.Call(ctx, core.NoInput{})
	_, as := errors.AsType[todos.TodoNotFound](err)
	_, is := err.(todos.TodoNotFound)
	if !as || !is || !errors.Is(err, todos.TodoNotFound{}) || err != (todos.TodoNotFound{}) {
		t.Error("one error:", err, as, is)
	}
	_, err = data.Call(ctx, core.NoInput{})
	if e, ok := errors.AsType[ops.TooManyCalls](err); !ok || e.Max != 3 {
		t.Error("error with data:", e, ok)
	}
	has(t, x.http("GET", "/b", "", ""), "404", "todo_not_found")
	has(t, x.http("GET", "/c", "", ""), "429", `"max":3`)
}

func TestCLIAndMCP(t *testing.T) {
	x := newTestApp(t)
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
	has(t, x.cli("todo", "create", "--authorization=ada"), "title: is required")
	has(t, x.cli("todo", "create", "--title"), "needs a value", "usage:")
	has(t, x.cli("todo", "get", "1"), `"title": "--help"`)
	has(t, x.cli("todo", "list", "--trace-id=t1"), `"trace": "t1"`)
	has(t, x.cli("pay", "10.50", "--authorization=ada"), `"amount": "10.50"`)
	has(t, x.cli("pay", "0.00", "--authorization=ada"), "more than 0.00")

	h, _ := mcp.Handler(x)
	list := serve(h, "POST", "/", "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`).Body.String()
	has(t, list, `"name":"admin_delete_all"`, `"amount":{"type":"string","example":"10.50"}`, `"maxLength":100`, `"trace"`)
	hasNot(t, list, "ser\":", "oken", "uthorization")
	has(t, serve(h, "POST", "/", "", `{bad`).Body.String(), "-32700")
	has(t, serve(h, "POST", "/", "", `{"jsonrpc":"2.0","id":1,"method":"x"}`).Body.String(), "-32601")
}

func TestMCPStops(t *testing.T) {
	in, keepOpen := io.Pipe()
	defer func() { _ = keepOpen.Close() }()
	a := app.New(
		auth.Config{FindUser: findUser},
		web.New(web.Config{}),
		cli.New(cli.Config{Out: io.Discard}),
		mcp.New(mcp.Config{In: in, Out: io.Discard}),
		cron.New(cron.Config{}),
		ws.New(ws.Config{}),
	)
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
	x := newTestApp(t)
	routes(x.App, &todos.Service{})
	b, err := web.Spec(x)
	if err != nil {
		t.Fatal(err)
	}
	if outPath := os.Getenv("ORIGO_DUMP_OPENAPI"); outPath != "" {
		if err := os.WriteFile(outPath, b, 0o600); err != nil {
			t.Fatal(err)
		}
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
	text := func(v any) string { c, _ := json.Marshal(v, json.Deterministic(true)); return string(c) }
	has(t, text(create.Responses), `"201"`, `"Location"`, `"400"`, `"enum":["invalid_token","sign_in_first"]`, `"402"`, `"enum":["title_taken"]`, `"500"`)
	has(t, text(create.RequestBody), `"title"`, `"maxLength":100`)
	hasNot(t, text(create.RequestBody), "ser", "oken")
	has(t, text(create.Security), `[{"auth":[]}]`)
	if create.Summary != "Create a todo" || len(create.Parameters) != 0 {
		t.Error(create.Summary, create.Parameters)
	}
	list := doc.Paths["/v1/todos"]["get"]
	has(t, text(list.Security), `[{"auth":[]},{}]`)
	has(t, text(list.Parameters), `"q"`, `"X-Trace"`)
	if get := doc.Paths["/v1/todos/{id}"]["get"]; get.Security != nil {
		t.Error(get.Security)
	}
	has(t, text(doc.Paths["/v1/admin/todos"]["delete"].Responses), `"204"`, `"wrong_role"`, `"sign_in_first"`)
	has(t, string(b), `"amount":{"type":"string","example":"10.50"}`, `"securitySchemes":{"auth"`, `"text/csv"`)
	has(t, x.http("GET", "/openapi.json", "", ""), `"openapi":"3.1.0"`)
}

type (
	badReason struct{ core.Invalid[badReason] }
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

func TestChannelMiddleware(t *testing.T) {
	x := newTestApp(t)
	var mcpResolved atomic.Int64
	x.Resolver("mcp_tag", func(context.Context, core.NoInput) (mcpTag, core.NoErrors) {
		mcpResolved.Add(1)
		return mcpTag{"from-mcp"}, nil
	})

	var seenReasons []string
	var seenClients []string
	var seenDryRuns []bool
	needsReason := func(ctx context.Context, in struct {
		Reason string `json:"reason" validate:"required"`
		mcpMeta
	}, next core.Next) core.Err[badReason] {
		if in.Reason == "bad" {
			return badReason{}
		}
		seenReasons = append(seenReasons, in.Reason+":"+in.Tag.Value)
		return next(ctx)
	}
	trackHTTP := func(ctx context.Context, in httpHeader, next core.Next) core.NoErrors {
		seenClients = append(seenClients, in.Client)
		return next(ctx)
	}
	trackCLI := func(ctx context.Context, in cliDryRun, next core.Next) core.NoErrors {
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
	api.HTTP("GET /health").Public().Command(func(context.Context, core.NoInput) (string, core.NoErrors) { return "ok", nil })

	has(t, x.http("POST", "/v1/todos", "ada", `{"title":"FromHTTP"}`), "201", `"title":"FromHTTP"`)
	has(t, x.http("POST", "/v1/todos", "ada", `{"title":"Bad","reason":"x"}`), "400", "is not a known field")
	has(t, x.http("GET", "/v1/health", "", ""), "200", `"ok"`)

	has(t, x.cli("todo", "create", "FromCLI", "--dryRun", "--authorization=ada"), `"title": "FromCLI"`)
	has(t, x.cli("todo", "create", "Nope", "--reason=x", "--authorization=ada"), "unknown flag --reason")
	help := x.cli("--help")
	has(t, help, "--dryRun")
	hasNot(t, help, "--reason")

	if out, err := create.Call(auth.WithUser(context.Background(), auth.User{Name: "ada"}), todos.NewTodo{Title: "FromCall"}); err != nil || out.Title != "FromCall" {
		t.Fatalf("Call failed: %+v, %v", out, err)
	}

	if n := mcpResolved.Load(); n != 0 {
		t.Fatalf("mcp_tag resolver ran %d times outside MCP", n)
	}

	has(t, x.tool("todo_create", "ada", `{"title":"NoReason"}`), `"isError":true`, "reason: is required")
	has(t, x.tool("todo_create", "ada", `{"title":"BadReason","reason":"bad"}`), `"isError":true`, "bad reason")
	has(t, x.tool("todo_create", "ada", `{"title":"FromMCP","reason":"audit"}`), `"isError":false`, `\"title\":\"FromMCP\"`)
	if n := mcpResolved.Load(); n != 3 {
		t.Fatalf("mcp_tag resolver ran %d times, want 3", n)
	}
	if len(seenReasons) != 1 || seenReasons[0] != "audit:from-mcp" {
		t.Errorf("seenReasons = %v", seenReasons)
	}
	if len(seenDryRuns) != 1 || !seenDryRuns[0] {
		t.Errorf("seenDryRuns = %v", seenDryRuns)
	}
	if len(seenClients) != 3 {
		t.Errorf("seenClients = %v", seenClients)
	}

	spec, err := web.Spec(x)
	if err != nil {
		t.Fatal(err)
	}
	has(t, string(spec), `"X-Client"`)
	hasNot(t, string(spec), `"reason"`, `"dryRun"`, `"bad_reason"`)

	h, err := mcp.Handler(x)
	if err != nil {
		t.Fatal(err)
	}
	list := serve(h, "POST", "/", "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`).Body.String()
	has(t, list, `"reason"`, `"required":["reason","title"]`)
	hasNot(t, list, `"dryRun"`, `"X-Client"`)
}

func TestLazyStartupSkippedOnHelpAndSpec(t *testing.T) {
	var initCalls atomic.Int64
	audit := core.NewLazy(func(context.Context) (string, error) {
		initCalls.Add(1)
		return "ready", nil
	}, nil)
	svc := &todos.Service{Audit: audit}
	var out bytes.Buffer
	a := app.New(
		auth.Config{FindUser: findUser},
		web.New(web.Config{Title: "Todos", Version: "test"}),
		cli.New(cli.Config{Out: &out}),
		mcp.New(mcp.Config{Path: "/mcp", Name: "todoapp", Version: "test"}),
		cron.New(cron.Config{}),
		ws.New(ws.Config{}),
	)
	routes(a, svc)

	if err := a.Exec(context.Background(), "--help"); err != nil {
		t.Fatal(err)
	}
	if _, err := web.Spec(a); err != nil {
		t.Fatal(err)
	}
	if got := initCalls.Load(); got != 0 {
		t.Fatalf("lazy initializer ran %d times during help/spec, want 0", got)
	}

	h, err := web.Handler(a)
	if err != nil {
		t.Fatal(err)
	}
	rec := serve(h, "POST", "/v1/todos", "ada", `{"title":"LazyItem"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d: %s", rec.Code, rec.Body.String())
	}
	if got := initCalls.Load(); got != 1 {
		t.Fatalf("lazy initializer ran %d times after command, want 1", got)
	}
	_ = audit.Close()
}

func TestNewFeaturesShowcase(t *testing.T) {
	svc := &todos.Service{}
	var out bytes.Buffer
	var errOut bytes.Buffer
	inBuf := strings.NewReader("n\n")
	a := app.New(
		auth.Config{FindUser: findUser},
		web.New(web.Config{Title: "Todos", Version: "0.4.0", Docs: &web.DocsConfig{}}),
		cli.New(cli.Config{In: inBuf, Out: &out, Err: &errOut}),
		mcp.New(mcp.Config{
			Path:      "/mcp",
			Name:      "todoapp",
			Version:   "0.4.0",
			Resources: mcpResources(svc),
			Prompts:   mcpPrompts(),
		}),
		cron.New(cron.Config{}),
		ws.New(ws.Config{}),
	)
	routes(a, svc)

	h, err := web.Handler(a)
	if err != nil {
		t.Fatal(err)
	}
	rec := serve(h, "GET", "/healthz", "", "")
	if rec.Code != http.StatusOK || rec.Body.String() != "ok\n" {
		t.Fatalf("/healthz = (%d, %q)", rec.Code, rec.Body.String())
	}
	spec, err := web.Spec(a)
	if err != nil {
		t.Fatal(err)
	}
	hasNot(t, string(spec), `"/healthz"`)
	has(t, string(spec), `"operationId":"summarizeTodos"`)

	rec = serve(h, "POST", "/v1/todos", "ada", `{"title":"Showcase"}`)
	if got := rec.Header().Get("X-Command"); got != "POST /v1/todos" {
		t.Fatalf("X-Command = %q, want %q", got, "POST /v1/todos")
	}

	if err := a.Exec(context.Background(), "todo", "summary"); err != nil {
		t.Fatal(err)
	}
	has(t, out.String(), "Version: 0.4.0", "Todos:   1")

	err = a.Exec(context.Background(), "admin", "delete-all", "--authorization=root")
	if core.ExitCode(err) != 2 || !strings.Contains(errOut.String(), "Delete all todos?") {
		t.Fatalf("declined delete-all = (%v, prompt=%q)", err, errOut.String())
	}
	if err := a.Exec(context.Background(), "admin", "delete-all", "--authorization=root", "--yes"); err != nil {
		t.Fatalf("delete-all --yes = %v", err)
	}

	var cronCmd *core.Info
	for _, c := range a.Commands() {
		if c.Address("cron") == "@every 1h" {
			cronCmd = c
			break
		}
	}
	if cronCmd == nil {
		t.Fatal("missing @every 1h cron command")
	}
	if err := cron.Trigger(context.Background(), a, cronCmd); err != nil {
		t.Fatal(err)
	}
	if svc.SweepCount() != 1 {
		t.Fatalf("SweepCount = %d, want 1", svc.SweepCount())
	}

	sumTool := serve(h, "POST", "/mcp", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"todo_summary","arguments":{}}}`).Body.String()
	has(t, sumTool, `"structuredContent":{"version":"0.4.0","count":0}`)

	statusRes := serve(h, "GET", "/v1/ops/status", "", "").Body.String()
	has(t, statusRes, `"version":"0.4.0"`, `"sweeps":1`, `"auditInitialized":false`)

	sweepRes := serve(h, "POST", "/v1/admin/sweep", "root", `{}`).Body.String()
	has(t, sweepRes, `"sweeps":2`)

	relBad := serve(h, "POST", "/v1/release", "ada", `{"version":"1.2.3","confirmVersion":"1.2.4","tags":["a","a"]}`)
	if relBad.Code != http.StatusBadRequest {
		t.Fatalf("invalid release status = %d: %s", relBad.Code, relBad.Body.String())
	}
	relOK := serve(h, "POST", "/v1/release", "ada", `{"version":"1.2.3","confirmVersion":"1.2.3","channel":"stable","slug":"v1-launch","color":"#38bdf8","host":"api.example.com","bindIp":"127.0.0.1","network":"10.0.0.0/8","releaseAt":"2026-12-05T12:00:00Z","contactPhone":"+14155552671","tags":["go","api"],"minReplicas":2,"maxReplicas":4}`)
	if relOK.Code != http.StatusOK {
		t.Fatalf("valid release status = %d: %s", relOK.Code, relOK.Body.String())
	}

	resRead := serve(h, "POST", "/mcp", "", `{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"todo://summary"}}`).Body.String()
	has(t, resRead, `"uri":"todo://summary"`, `\"version\":\"0.4.0\"`)

	statusRead := serve(h, "POST", "/mcp", "", `{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"todo://status"}}`).Body.String()
	has(t, statusRead, `"uri":"todo://status"`, `\"sweeps\":2`)

	promptGet := serve(h, "POST", "/mcp", "", `{"jsonrpc":"2.0","id":3,"method":"prompts/get","params":{"name":"plan_todos","arguments":{"focus":"urgent"}}}`).Body.String()
	has(t, promptGet, "urgent")
}

func TestInvalidTokenIs401(t *testing.T) {
	x := newTestApp(t)
	routes(x.App, &todos.Service{})
	got := x.http("GET", "/v1/me", "mallory", "")
	has(t, got, "401", `"code":"invalid_token"`)
	hasNot(t, got, "mallory")
	has(t, x.tool("me", "mallory", "{}"), `"isError":true`, "invalid token")

	t.Setenv("TODOAPP_USER_TOKEN", "s3cret") // the demo default "ada" stops working
	has(t, x.http("GET", "/v1/me", "ada", ""), "401")
	has(t, x.http("GET", "/v1/me", "s3cret", ""), "200", `"name":"ada"`)
}

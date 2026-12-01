package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"example.com/playground/app"
	"example.com/playground/auth"
	"example.com/playground/store"
	"example.com/playground/teams"
	"example.com/playground/todos"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
)

func init() { slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil))) }

// testApp has its own file. Handler doesn't run Init, so the test opens the store.
func testApp(t *testing.T) (*app.App, options) {
	o := options{db: filepath.Join(t.TempDir(), "db.json"), addr: "127.0.0.1:0", sweep: "@every 1h"}
	if err := (&store.Store{Path: o.db}).Open(); err != nil {
		t.Fatal(err)
	}
	return newApp(o), o
}

func TestHTTP(t *testing.T) {
	a, _ := testApp(t)
	h, err := a.Handler()
	if err != nil {
		t.Fatal(err)
	}
	mcp := func(tool, args string) string {
		return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`
	}
	for _, x := range []struct {
		method, path, body, who string
		status                  int
		part                    string
	}{
		{"POST", "/todos", `{"title":" Milk ","team":"Core"}`, "ada", 201, `{"id":1,"title":"Milk","by":"ada","team":"core"`},
		{"POST", "/todos", `{"title":"Milk"}`, "", 401, `"code":"sign_in_first"`},
		{"POST", "/todos", `{"title":"Milk"}`, "mallory", 401, `"code":"sign_in_first"`},
		{"PUT", "/todos/5", `{"title":"Milk","token":"ada"}`, "", 401, `sign_in_first`}, // 401 before the input
		// todo.create is on MCP, so ops.Reasons wraps it. Its rule is on the whole app, so it runs
		// before .SignedIn() and reads the body first: here a bad body is a 400, not a 401.
		{"POST", "/todos", `{"title":"Milk","token":"ada"}`, "", 400, `"token","message":"is not a known field"`},
		{"POST", "/todos", `{"title":"Milk","token":"ada"}`, "bob", 400, `"token","message":"is not a known field"`},
		{"POST", "/todos", `{}`, "ada", 400, `"field":"title","message":"is required"`},
		{"POST", "/todos", `{"title":"inbox"}`, "ada", 400, `"code":"title_reserved"`},
		{"POST", "/todos", `{"title":"$gold"}`, "ada", 402, `"code":"no_credit"`},
		{"GET", "/todos/1", "", "", 200, `"title":"Milk"`},
		{"GET", "/todos/9", "", "", 404, `"code":"todo_not_found"`},
		{"GET", "/todos?q=MILK", "", "", 200, `[{"id":1`},
		{"GET", "/todos?q=tea", "", "", 200, `[]`},
		{"PUT", "/todos/7", `{"title":"Bread"}`, "bob", 201, `{"id":7,"title":"Bread"`},
		{"PUT", "/todos/7", `{"title":"Bread 2"}`, "bob", 200, `"title":"Bread 2"`},
		{"POST", "/todos/1/archive", "", "ada", 200, `"archived":true`},
		{"POST", "/todos/1/archive", "", "ada", 409, `"code":"already_archived"`},
		{"GET", "/todos?archived=true", "", "", 200, `[{"id":1`},
		{"GET", "/teams/core/todos", "", "bob", 200, `[{"id":1`},
		{"GET", "/teams/ops/todos", "", "ada", 403, `"code":"not_a_member"`},
		{"GET", "/todos/export", "", "", 200, "1,Milk,ada,core,true"},
		{"DELETE", "/todos/7", "", "bob", 204, ""},
		{"DELETE", "/todos/7", "", "bob", 404, `"code":"todo_not_found"`},
		{"POST", "/session", `{"name":"ada","password":"ada-pass"}`, "", 200, `{"token":"ada"}`},
		{"POST", "/session", `{"name":"ada","password":"no"}`, "", 401, `"code":"wrong_password"`},
		{"GET", "/session", "", "bob", 200, `"teams":["ops","core"]`},
		{"POST", "/logout", "", "", 204, ""},
		{"GET", "/health", "", "", 200, "ok"},
		{"GET", "/", "", "", 200, "<title>gowuwu playground</title>"},
		{"GET", "/docs", "", "", 200, "/openapi.json"},
		{"GET", "/source/todos/create.go", "", "", 200, "func (s *Service) Create("},
		{"POST", "/sweep", "", "ada", 404, ""}, // cron and CLI only
		{"POST", "/mcp", mcp("todo_get", `{"id":1}`), "", 200, "needs reason"},
		{"POST", "/mcp", mcp("todo_get", `{"id":1,"reason":"asked"}`), "", 200, "Milk"},
		{"POST", "/mcp", mcp("todo_create", `{"title":"x","reason":"r","authorization":"ada"}`), "", 200, "authorization is not a known field"},
	} {
		r := httptest.NewRequest(x.method, x.path, strings.NewReader(x.body))
		r.Header.Set("Content-Type", "application/json")
		if x.who != "" {
			r.Header.Set("Authorization", x.who)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != x.status || !strings.Contains(w.Body.String(), x.part) {
			t.Errorf("%s %s: got %d %s, want %d %s", x.method, x.path, w.Code, w.Body, x.status, x.part)
		}
		switch x.path + " " + w.Result().Status {
		case "/todos 201 Created":
			if w.Header().Get("Location") != "/todos/1" {
				t.Error("Location", w.Header())
			}
		case "/logout 204 No Content":
			if !strings.Contains(w.Header().Get("Set-Cookie"), "Max-Age=0") {
				t.Error("cookie", w.Header())
			}
		}
	}
}

func TestLimitAndPages(t *testing.T) {
	a, _ := testApp(t)
	if err := a.Build(); err != nil {
		t.Fatal(err)
	}
	ctx := auth.WithUser(t.Context(), auth.User{Name: "ada"})
	for range 20 {
		if _, err := a.Call(ctx, todos.TodoCommands.Create, todos.NewTodo{Title: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	_, err := a.Call(ctx, todos.TodoCommands.Create, todos.NewTodo{Title: "x"})
	if many, ok := errors.AsType[todos.TooManyTodos](err); !ok || many.Max != 20 || many.RetryAfter != 60 {
		t.Error(err)
	}
	page, _ := a.Call(ctx, todos.TodoCommands.List, todos.Search{Page: 4})
	if len(page.Todos) != 5 || page.Link != "" {
		t.Error(page)
	}
	page, _ = a.Call(ctx, todos.TodoCommands.List, todos.Search{Page: 1})
	if !strings.Contains(page.Link, "page=2") {
		t.Error(page.Link)
	}
}

func TestCall(t *testing.T) {
	a, _ := testApp(t)
	if err := a.Build(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Call(t.Context(), todos.TodoCommands.Create, todos.NewTodo{Title: "x"}); !errors.Is(err, auth.SignInFirst{}) {
		t.Error("Call applies the rules:", err)
	}
	ctx := auth.WithUser(t.Context(), auth.User{Name: "ada", Teams: []string{"core"}})
	created, err := a.Call(ctx, todos.TodoCommands.Create, todos.NewTodo{Title: " Tea ", Team: "core"})
	if err != nil || created.Title != "Tea" || created.Location != "/todos/1" {
		t.Error(created, err)
	}
	if _, err := a.Call(ctx, todos.TodoCommands.Create, todos.NewTodo{Title: " "}); err == nil {
		t.Error("Call validates after InTransform")
	}
	if _, err := a.Call(ctx, todos.TodoCommands.Get, todos.TodoID{ID: 9}); !errors.Is(err, todos.TodoNotFound{}) {
		t.Error(err)
	}
	if _, err := a.Call(ctx, teams.TeamCommands.Todos, teams.Team{Team: "ops"}); !errors.Is(err, teams.NotAMember{}) {
		t.Error("the member rule runs with Call too:", err)
	}
}

// Only a wrong token is a 401. If the users can't be read, it is a 500.
func TestFindUserFails(t *testing.T) {
	a := gowuwu.NewApp[app.App](auth.Config{FindUser: func(context.Context, string) (auth.User, error) {
		return auth.User{}, errors.New("the database is down")
	}})
	a.Branch().SignedIn().Handle("GET /", html(nil))
	h, err := a.Handler()
	if err != nil {
		t.Fatal(err)
	}
	r, w := httptest.NewRequest("GET", "/", nil), httptest.NewRecorder()
	r.Header.Set("Authorization", "ada")
	if h.ServeHTTP(w, r); w.Code != 500 || strings.Contains(w.Body.String(), "database") {
		t.Error(w.Code, w.Body)
	}
}

func TestCheckAll(t *testing.T) {
	a, _ := testApp(t)
	gowuwu.CheckAll[todos.TodoCommands](t, a)
	gowuwu.CheckAll[teams.TeamCommands](t, a)
	gowuwu.CheckAll[auth.SessionCommands](t, a)
}

func TestCLI(t *testing.T) {
	_, o := testApp(t)
	run := func(answer string, args ...string) (string, error) {
		var out bytes.Buffer
		cli.Out, cli.In = &out, strings.NewReader(answer)
		err := newApp(o).Exec(t.Context(), args...)
		return out.String(), err
	}
	if _, err := run("", "todo", "create", "Milk"); err == nil {
		t.Error("no token")
	}
	if out, err := run("", "todo", "create", "Milk", "--authorization", "ada"); err != nil || !strings.Contains(out, `"by": "ada"`) {
		t.Error(out, err)
	}
	if _, err := run("n\n", "todo", "delete", "1", "--authorization", "ada"); err == nil {
		t.Error("answered no, but deleted")
	}
	if _, err := run("", "todo", "delete", "1", "--yes", "--authorization", "ada"); err != nil {
		t.Error(err)
	}
	if out, _ := run("", "session", "logout"); strings.Contains(out, "SECRET") {
		t.Error("the CLI printed the cookie")
	}
	if out, err := run("", "--help"); err != nil || !strings.Contains(out, "team todos --team") {
		t.Error(out, err)
	}
	o.db = filepath.Join(t.TempDir(), "none.json")
	if out, err := run("", "todo", "create", "--help"); err != nil || !strings.Contains(out, "todo create --title") || strings.Contains(out, "todo list") {
		t.Error(out, err)
	}
	if _, err := os.Stat(o.db); !os.IsNotExist(err) {
		t.Error("help ran Init")
	}
}

func TestQueue(t *testing.T) {
	a, _ := testApp(t)
	if err := a.Build(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, body := range map[string]string{
		"ok.json":    `{"token":"ada","data":{"title":"from queue"}}`,
		"spoof.json": `{"data":{"title":"x","token":"ada"}}`,
		"bad.json":   `{"token":"ada","data":{}}`,
	} {
		f := filepath.Join(dir, name)
		if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		err := handle(t.Context(), a, f)
		if want := map[string]string{"ok.json": "", "spoof.json": "sign in first", "bad.json": "title is required"}[name]; want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", name, err, want)
		}
	}
}

func TestSpec(t *testing.T) {
	a, _ := testApp(t)
	spec, err := a.Spec()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"already_archived"`, `"Retry-After"`, `"Location"`, `"not_a_member"`, `"needs_reason"`, `"maxLength":100`} {
		if !strings.Contains(string(spec), want) {
			t.Error("missing", want)
		}
	}
}

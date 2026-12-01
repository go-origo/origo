package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/todoapp/app"
	"example.com/todoapp/auth"
	"example.com/todoapp/health"
	"example.com/todoapp/ops"
	"example.com/todoapp/reports"
	"example.com/todoapp/todos"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/web"
)

func init() { slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil))) }

func TestHTTP(t *testing.T) {
	h, err := routes(todos.New()).Handler()
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		method, path, body, who string
		status                  int
		part                    string
	}{
		{"POST", "/todos", `{"title":" Milk "}`, "ada", 201, `{"id":1,"title":"Milk","by":"ada"}`},
		{"POST", "/todos", `{"title":"Milk"}`, "", 401, `"code":"sign_in_first","detail":"sign in first"`},
		{"POST", "/todos", `{}`, "ada", 400, `"code":"invalid_input"`},
		{"POST", "/todos", `{"title":"inbox"}`, "ada", 400, `"code":"title_reserved"`},
		{"POST", "/todos", `{"title":"paid"}`, "ada", 402, `"code":"no_credit","detail":"no credit left"`},
		{"POST", "/todos", `{"title":"many"}`, "ada", 429, `"max":500`},
		{"GET", "/todos", "", "", 200, `[{"id":1`},
		{"GET", "/todos/99", "", "", 404, `"code":"todo_not_found"`},
		{"PUT", "/todos/1", `{"title":"x"}`, "", 200, `{"id":1,"title":"x"`},
		{"PUT", "/todos/2", `{"title":"x"}`, "", 201, `{"id":2`},
		{"PUT", "/todos/3", `{"title":"x"}`, "", 500, `"code":"internal"`},
		{"POST", "/todos/9/archive", "", "", 409, `"code":"already_archived"`},
		{"GET", "/todos/export", "", "", 200, "1,Milk"},
		{"POST", "/logout", "", "", 204, ""},
		{"POST", "/session", `{"name":"ada","password":"right"}`, "", 200, `{"token":"ada"}`},
		{"POST", "/session", `{"name":"ada","password":"no"}`, "", 401, `"code":"wrong_password"`},
		{"GET", "/session", "", "ada", 200, `{"name":"ada"}`},
		{"GET", "/session", "", "", 401, `"code":"sign_in_first"`},
		{"GET", "/nothing", "", "", 404, `"code":"not_found"`},
		{"POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"todo_get","arguments":{"id":1}}}`, "", 200, "Milk"},
		{"POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"todo_get","arguments":{"id":99}}}`, "", 200, "todo not found"},
		{"POST", "/sweep", "", "", 500, `"code":"internal"`},
	} {
		r := httptest.NewRequest(x.method, x.path, strings.NewReader(x.body))
		r.Header.Set("Content-Type", "application/json")
		if x.who != "" {
			r.Header.Set("Authorization", x.who)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		hd := w.Header()
		t.Logf("%-6s %-18s %d %s | type=%s location=%s link=%s cookie=%s retry=%s", x.method, x.path, w.Code, strings.TrimSpace(w.Body.String()), hd.Get("Content-Type"), hd.Get("Location"), hd.Get("Link"), hd.Get("Set-Cookie"), hd.Get("Retry-After"))
		if w.Code != x.status || !strings.Contains(w.Body.String(), x.part) {
			t.Errorf("want %d %s", x.status, x.part)
		}
	}
}

func TestCall(t *testing.T) {
	a := routes(todos.New())
	if err := a.Build(); err != nil {
		t.Fatal(err)
	}
	ctx := auth.WithUser(t.Context(), auth.User{Name: "bob"})
	out, err := reports.Make(ctx, a, " Tea ")
	if err != nil || out.Title != "Tea" || out.Location != "/todos/1" {
		t.Error(out, err)
	}
	if _, err := reports.Make(t.Context(), a, "Tea"); !errors.Is(err, auth.SignInFirst{}) {
		t.Error(err)
	}
	_, err = a.Call(ctx, todos.TodoCommands.Create, todos.NewTodo{Title: "many"})
	if many, ok := errors.AsType[todos.TooManyTodos](err); !ok || many.Max != 500 || err.Error() != "too many todos" {
		t.Error(err)
	}
	if _, err := a.Call(ctx, todos.TodoCommands.Get, todos.TodoID{ID: 99}); !errors.Is(err, todos.TodoNotFound{}) || err.Error() != "db: todo not found" {
		t.Error(err)
	}
	if _, err := a.Call(ctx, auth.SessionCommands.Me, nil); err != nil {
		t.Error(err)
	}
	if _, err := reports.Make(ctx, a, ""); err == nil {
		t.Error("empty title")
	}
}

type quick struct{ todos.TodoCommands } // a decorator: it changes one command, the rest goes through

func (quick) Get(c *app.Ctx[todos.TodoID]) (todos.Todo, gowuwu.Err[todos.TodoNotFound]) {
	return todos.Todo{ID: 42}, nil
}

func TestDecorator(t *testing.T) {
	a := routes(quick{todos.New()})
	if err := a.Build(); err != nil {
		t.Fatal(err)
	}
	got, err := a.Call(t.Context(), todos.TodoCommands.Get, todos.TodoID{ID: 1})
	list, err2 := a.Call(t.Context(), todos.TodoCommands.List, nil)
	if got.ID != 42 || err != nil || len(list.Todos) != 1 || err2 != nil {
		t.Error(got, err, list, err2)
	}
}

func TestCLI(t *testing.T) {
	s := &todos.Service{}
	run := func(answer string, args ...string) (string, error) {
		var out bytes.Buffer
		cli.Out, cli.In = &out, strings.NewReader(answer)
		err := routes(s).Exec(t.Context(), args...)
		return out.String(), err
	}
	for _, x := range []struct {
		answer, args string
		deleted      int
	}{
		{"n\n", "todo delete 7", 0}, {"y\n", "todo delete 7", 1}, {"", "todo delete 8 --yes", 2}, {"y\n", "todo delete 500", 2},
	} {
		out, err := run(x.answer, strings.Fields(x.args)...)
		t.Logf("%-22s out=%q err=%v deleted=%v", x.args, out, err, s.Deleted)
		if len(s.Deleted) != x.deleted {
			t.Error("deleted", s.Deleted)
		}
	}
	out, err := run("", "todo", "logout")
	t.Logf("logout out=%q err=%v", out, err)
	if strings.Contains(out, "SECRET") {
		t.Error("the cookie was printed")
	}
	out, err = run("", "todo", "create", "Milk", "--authorization", "ada")
	t.Logf("create out=%s err=%v", strings.Join(strings.Fields(out), ""), err)
}

func TestQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var got []string
	a := newApp(web.Config{Addr: "127.0.0.1:0"})
	a.Use(addTodos(todos.New()))
	a.Use(fromQueue(func(ctx context.Context, handle func(Message) error) error {
		for _, m := range []Message{
			{"ada", []byte(`{"title":"x"}`)},
			{"", []byte(`{"title":"x"}`)},
			{"", []byte(`{"title":"x","token":"ada","Authorization":"ada"}`)},
			{"ada", []byte(`{}`)},
			{"ada", []byte(`{"title":1}`)},
		} {
			got = append(got, fmt.Sprint(handle(m)))
		}
		cancel()
		return nil
	}))
	if err := a.Exec(ctx); err != nil {
		t.Error(err)
	}
	want := []string{"<nil>", "sign in first", "sign in first", "title is required", "cannot unmarshal"}
	for i, w := range want {
		if t.Log(got[i]); !strings.Contains(got[i], w) {
			t.Errorf("message %d: want %q", i, w)
		}
	}
}

func TestSpec(t *testing.T) {
	spec, err := routes(todos.New()).Spec()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"already_archived"`, `"Retry-After"`, `"Location"`, `"maxLength":100`} {
		if !strings.Contains(string(spec), want) {
			t.Error("missing", want)
		}
	}
}

type (
	Copied struct {
		gowuwu.NotFound[todos.TodoNotFound]
	}
	NoStatus struct{ gowuwu.Fail[NoStatus] }
	BadCode  struct {
		gowuwu.Fail[BadCode] `status:"400" code:"Bad Code"`
	}
	SameCode struct {
		gowuwu.Fail[SameCode] `status:"400" code:"todo_not_found"`
	}
	TwoStatuses struct {
		gowuwu.NotFound[TwoStatuses] `status:"402"`
	}
	Renamed struct {
		gowuwu.NotFound[Renamed] `code:"old_name" message:"an old name"`
	}
	HelpFlag struct{ Help string }
)

type BadCommands interface {
	One(c *app.Ctx[gowuwu.NoInput]) (int, gowuwu.Err4[Copied, NoStatus, BadCode, SameCode])
	Two(c *app.Ctx[gowuwu.NoInput]) (int, gowuwu.Err2[todos.TodoNotFound, SameCode])
	Three(c *app.Ctx[gowuwu.NoInput]) (int, gowuwu.Err[*SameCode])
	Twice(c *app.Ctx[gowuwu.NoInput]) (int, gowuwu.NoErrors)
	Status(c *app.Ctx[gowuwu.NoInput]) (int, gowuwu.Err[TwoStatuses])
	Renamed(c *app.Ctx[gowuwu.NoInput]) (int, gowuwu.Err[Renamed])
	Help(c *app.Ctx[HelpFlag]) (int, gowuwu.NoErrors)
}

type bad struct{ BadCommands } // only Build runs, so it needs no methods

func newApp(configs ...any) *app.App {
	return gowuwu.NewApp[app.App](append(configs, auth.Config{FindUser: findUser})...)
}

func TestBuildErrors(t *testing.T) {
	show := func(name string, err error, want string) {
		t.Helper()
		if t.Logf("%s:\n%v", name, err); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q", name, want)
		}
	}
	var wrong BadCommands = bad{}
	a := newApp()
	a.Add(wrong.One)
	a.Add(wrong.Two)
	a.Add(wrong.Three)
	show("bad errors", a.Build(), "use only a-z")
	st := newApp()
	st.Add(wrong.Status)
	show("a shortcut with a status", st.Build(), `remove status:"402"`)
	inRule := newApp()
	inRule.Wrap(func(c *gowuwu.Ctx[gowuwu.NoInput], next gowuwu.Next) error { return next(c) }, TwoStatuses{})
	show("a shortcut with a status, in a rule", inRule.Build(), `remove status:"402"`)
	ok := newApp()
	ok.Add(wrong.Renamed).Get("/renamed")
	if spec, err := ok.Spec(); err != nil || !strings.Contains(string(spec), `"old_name"`) {
		t.Error("a shortcut can have a code and a message:", err)
	}
	hf := newApp()
	hf.Add(wrong.Help).CLI()
	show("a field called Help", hf.Build(), "--help would have two meanings")
	show("no config", gowuwu.NewApp[app.App]().Build(), "FindUser")
	show("unknown config", newApp(struct{ X int }{}).Build(), "nothing uses the config")
	show("extension needs web", gowuwu.New().Use(health.Check).Build(), "web.Routes")
	c := newApp()
	c.Command(auth.SessionCommands.Me).CLI()
	show("command not added", c.Build(), "use Add")

	s := &todos.Service{}
	d := newApp()
	d.Add(s.Get)
	show("a pointer, not the interface", d.Build(), "doesn't come from an interface")
	q := quick{todos.New()}
	e := newApp()
	e.Add(q.Get)
	show("a struct, not the interface", e.Build(), "doesn't come from an interface")
	var crud CrudCommands[int] = ran{}
	g := newApp()
	g.Add(crud.Run)
	show("a generic interface", g.Build(), "doesn't come from an interface")
	f := newApp()
	f.Add(wrong.Twice)
	f.Add(wrong.Twice)
	show("the same name twice", f.Build(), "are both called")

	_, err := newApp().Branch().Handler()
	show("Handler on a branch", err, "only on the whole app")
	_, err = newApp().Branch().Spec()
	show("Spec on a branch", err, "only on the whole app")
	show("Exec on a branch", newApp().Branch().Exec(t.Context()), "only on the whole app")
}

// missing records the errors of CheckAll.
type missing []string

func (m *missing) Helper()                           {}
func (m *missing) Errorf(format string, args ...any) { *m = append(*m, fmt.Sprintf(format, args...)) }

type BothCommands interface {
	OneCommands
	More(c *app.Ctx[gowuwu.NoInput]) (string, gowuwu.NoErrors)
}
type both struct{ ran }

func (both) More(c *app.Ctx[gowuwu.NoInput]) (string, gowuwu.NoErrors) { return "more", nil }

func TestCheckAll(t *testing.T) {
	a := routes(todos.New())
	gowuwu.CheckAll[todos.TodoCommands](t, a)
	gowuwu.CheckAll[auth.SessionCommands](t, a)

	var b BothCommands = both{}
	a = newApp()
	a.Add(b.Run)
	for _, x := range []struct {
		check func(*missing)
		want  string
	}{
		{func(m *missing) { gowuwu.CheckAll[BothCommands](m, a) }, "BothCommands.More was never added"},
		{func(m *missing) { gowuwu.CheckAll[OneCommands](m, a) }, "OneCommands.Run was never added"}, // another command
		{func(m *missing) { gowuwu.CheckAll[todos.Service](m, a) }, "needs an interface"},
	} {
		var m missing
		x.check(&m)
		if t.Log(m); len(m) != 1 || !strings.Contains(m[0], x.want) {
			t.Error("want", x.want)
		}
	}
}

// Two values of the same interface, in two branches.
func TestTwoInstances(t *testing.T) {
	a := newApp()
	var first, second OneCommands = ran{}, other{}
	one, two := a.Branch(), a.Branch()
	one.Add(first.Run)
	two.Add(second.Run).Name("other.run")
	if err := a.Build(); err != nil {
		t.Fatal(err)
	}
	x, err := one.Call(t.Context(), OneCommands.Run, nil)
	y, err2 := two.Call(t.Context(), OneCommands.Run, nil)
	_, err3 := a.Call(t.Context(), OneCommands.Run, nil)
	if x != "ok" || y != "other" || err != nil || err2 != nil || err3 == nil {
		t.Error(x, y, err, err2, err3)
	}
}

type other struct{}

func (other) Run(c *app.Ctx[gowuwu.NoInput]) (string, gowuwu.NoErrors) { return "other", nil }

type OneCommands interface {
	Run(c *app.Ctx[gowuwu.NoInput]) (string, gowuwu.NoErrors)
}
type CrudCommands[T any] interface {
	Run(c *app.Ctx[gowuwu.NoInput]) (string, gowuwu.NoErrors)
}
type OtherCommands interface {
	Run(c *app.Ctx[gowuwu.NoInput]) (string, gowuwu.NoErrors)
}
type ran struct{}

func (ran) Run(c *app.Ctx[gowuwu.NoInput]) (string, gowuwu.NoErrors) { return "ok", nil }

// An extension acts where it is used: on that App and below, not above or beside it.
func TestScope(t *testing.T) {
	var log []string
	mark := func(s string) func(*gowuwu.App) {
		return func(a *gowuwu.App) {
			a.Wrap(func(c *gowuwu.Ctx[gowuwu.NoInput], next gowuwu.Next) error { log = append(log, s); return next(c) })
		}
	}
	a := newApp()
	var one OneCommands = ran{}
	var other OtherCommands = ran{}
	a.Use(mark("all"))
	admin := a.Branch().Use(mark("admin"))
	admin.Add(one.Run).Use(mark("command"))
	a.Add(other.Run)
	if err := a.Build(); err != nil {
		t.Fatal(err)
	}
	a.Call(t.Context(), OneCommands.Run, nil)
	a.Call(t.Context(), OtherCommands.Run, nil)
	if got := strings.Join(log, " "); got != "all admin command all" {
		t.Error(got)
	}
}

func TestFullExtension(t *testing.T) {
	var mu sync.Mutex
	var log []string
	add := func(s string) { mu.Lock(); defer mu.Unlock(); log = append(log, s) }
	worked := make(chan bool)
	monitor := ops.Monitor(func() func() { add("open"); return func() { add("close") } },
		func() { add("work"); close(worked) }, func(name string) { add(name) })

	h, err := routes(todos.New()).Use(monitor).Use(health.Check).Handler()
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/health", nil))
	if w.Body.String() != "ok" || !slices.Contains(log, "todo.create") || !slices.Contains(log, "session.signIn") {
		t.Error(w.Body, log)
	}
	log = nil

	t.Setenv("PORT", "0")
	a := newApp(web.Config{Addr: "127.0.0.1:0"})
	var one OneCommands = ran{}
	a.Use(monitor)
	a.Add(one.Run).Get("/x")
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-worked; cancel() }()
	if err := a.Exec(ctx); err != nil {
		t.Error(err)
	}
	t.Log("run:", log)
	if i, j, k := slices.Index(log, "open"), slices.Index(log, "work"), slices.Index(log, "close"); i < 0 || j < i || k < j {
		t.Error("order", log)
	}
}

func TestCron(t *testing.T) {
	runs := make(chan bool, 100)
	a := newApp(web.Config{Addr: "127.0.0.1:0"})
	var one OneCommands = ran{}
	a.Use(func(a *gowuwu.App) {
		a.Wrap(func(c *gowuwu.Ctx[gowuwu.NoInput], next gowuwu.Next) error {
			runs <- c.Channel() == gowuwu.Cron && c.CommandName() == "one.run"
			return next(c)
		})
	})
	a.Add(one.Run).Cron("@every 10ms")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	go func() {
		if !<-runs || !<-runs {
			t.Error("the channel or the name is wrong")
		}
		cancel()
	}()
	if err := a.Exec(ctx); err != nil || ctx.Err() != context.Canceled {
		t.Error(err, ctx.Err())
	}
}

// An app with only the CLI. auth and ops work there too, without HTTP.
type cliApp struct {
	gowuwu.Core[cliApp]
	cli.CommandLine[cliApp]
	auth.Auth[cliApp]
}

func TestWithoutHTTP(t *testing.T) {
	run := func(connect bool, args ...string) (string, []string, error) {
		var out bytes.Buffer
		var log []string
		cli.Out = &out
		a := gowuwu.NewApp[cliApp](auth.Config{FindUser: findUser, Login: login})
		a.Use(ops.Monitor(func() func() { log = append(log, "open"); return func() { log = append(log, "close") } }, func() {}, func(string) {}))
		if connect {
			a.Command(auth.SessionCommands.SignIn).CLI()
			a.Command(auth.SessionCommands.Me).CLI()
		}
		err := a.Exec(t.Context(), args...)
		return strings.Join(strings.Fields(out.String()), ""), log, err
	}
	for _, x := range []struct {
		args, out, err string
	}{
		{"session signIn ada right", `{"token":"ada"}`, ""},
		{"session signIn ada no", "", "wrong password"},
		{"session me --authorization ada", `{"name":"ada"}`, ""},
		{"session me", "", "sign in first"},
	} {
		out, log, err := run(true, strings.Fields(x.args)...)
		t.Logf("%-38s out=%s err=%v %v", x.args, out, err, log)
		if out != x.out || (err == nil) != (x.err == "") || err != nil && err.Error() != x.err || strings.Join(log, " ") != "open close" {
			t.Error("want", x.out, x.err)
		}
	}
	// Help never opens anything and never runs a command, even with valid or wrong arguments.
	for _, x := range []struct{ args, want, not string }{
		{"--help", "sessionme[--authorization]", ""},
		{"help", "sessionsignIn", ""},
		{"session --help", "sessionme[--authorization]", ""},
		{"session me --help", "sessionme[--authorization]", "signIn"},
		{"session me -h", "sessionme[--authorization]", "signIn"},
		{"session me --authorization ada --help", "sessionme[--authorization]", "{"},
		{"session signIn ada right --help", "sessionsignIn--name...", "{"},
		{"session signIn --wrong --help", "sessionsignIn--name...", "sessionme"},
		{"session signIn --name --help", "sessionsignIn--name...", "sessionme"},
	} {
		out, log, err := run(true, strings.Fields(x.args)...)
		if err != nil || log != nil || !strings.Contains(out, x.want) || x.not != "" && strings.Contains(out, x.not) {
			t.Errorf("%s: out=%s log=%v err=%v", x.args, out, log, err)
		}
	}
	if out, log, err := run(true, "session", "signIn", "--name=--help", "right"); err != nil || out != `{"token":"--help"}` || strings.Join(log, " ") != "open close" {
		t.Error("--help after = is a normal value:", out, log, err)
	}
	// The CLI doesn't know this command, so Init runs, as for any other one.
	if out, log, err := run(true, "migrate", "--help"); err == nil || out != "" || strings.Join(log, " ") != "open close" {
		t.Error("an unknown command isn't help of the CLI:", out, log, err)
	}
	if out, _, err := run(false, "session", "me"); err == nil || out != "" {
		t.Error("a command nobody connected can run:", out)
	}
}

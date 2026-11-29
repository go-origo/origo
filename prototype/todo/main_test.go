package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"example.com/timeout"
	"example.com/zone"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/cron"
	"github.com/gowuwu/gowuwu/web"
)

type none = gowuwu.NoInput

func ok(c *gowuwu.Ctx[none]) (string, error)  { return "ok", nil }
func ok2(c *gowuwu.Ctx[none]) (string, error) { return "ok2", nil }

func do(t *testing.T, h http.Handler, method, path, body string, head ...string) (int, string) {
	t.Helper()
	s := httptest.NewServer(h)
	defer s.Close()
	r, _ := http.NewRequest(method, s.URL+path, strings.NewReader(body))
	for i := 0; i < len(head); i += 2 {
		r.Header.Set(head[i], head[i+1])
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		return 0, err.Error()
	}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return res.StatusCode, string(b) + "|" + err.Error()
	}
	return res.StatusCode, string(b)
}

func want(t *testing.T, code int, got string, wantCode int, part string) {
	t.Helper()
	if code != wantCode || !strings.Contains(got, part) {
		t.Errorf("got %d %s, want %d %s", code, got, wantCode, part)
	}
}

func TestTodo(t *testing.T) {
	app := newApp()
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	c, b := do(t, h, "POST", "/todos", `{"title":"Read"}`, "X", "x")
	want(t, c, b, 201, "+09:00")
	c, b = do(t, h, "POST", "/todos", `{"title":"x","zone":"y"}`)
	want(t, c, b, 400, "zone")
	c, b = do(t, h, "GET", "/todos?done=false", "")
	want(t, c, b, 200, "Buy milk")
	c, b = do(t, h, "PUT", "/todos/1", `{"title":"Oat milk","done":true}`)
	want(t, c, b, 200, "Oat milk")
	c, b = do(t, h, "GET", "/todos/export", "")
	want(t, c, b, 200, "}\n{")
	c, b = do(t, h, "GET", "/todos/export", "", "Accept", "text/event-stream")
	want(t, c, b, 200, "data: {")
	c, b = do(t, h, "DELETE", "/todos/1", "")
	want(t, c, b, 204, "")
	c, b = do(t, h, "GET", "/todos/1", "")
	want(t, c, b, 404, "todo not found")
	c, b = do(t, h, "POST", "/mcp", `{"id":1,"method":"tools/list"}`)
	for _, name := range []string{"todos_list", "todos_get", "todos_update"} {
		want(t, c, b, 200, name)
	}
	if strings.Contains(b, "todos_delete") || strings.Contains(b, "todos_export") || strings.Contains(b, "todos_cleanup") {
		t.Error(b)
	}
	c, b = do(t, h, "POST", "/mcp", `{"id":1,"method":"tools/call","params":{"name":"todos_get","arguments":{"id":2}}}`)
	want(t, c, b, 200, "Read")

	spec, _ := app.Spec()
	var doc struct {
		Paths map[string]map[string]struct{ Responses map[string]any }
	}
	if err := json.Unmarshal(spec, &doc); err != nil {
		t.Fatal(err)
	}
	for p, ops := range doc.Paths {
		for m, op := range ops {
			codes := []string{}
			for code := range op.Responses {
				codes = append(codes, code)
			}
			t.Log(m, p, codes)
		}
	}
	if r := doc.Paths["/todos/{id}"]["get"].Responses; r["404"] == nil || r["504"] == nil {
		t.Error(r)
	}
	for _, cmd := range app.Commands() {
		var on []string
		for _, ch := range []string{"http", "cli", "mcp", "cron"} {
			if a, ok := cmd.Exposed(ch); ok {
				on = append(on, ch+"="+a)
			}
		}
		t.Log(on)
	}
}

func TestCLI(t *testing.T) {
	var out bytes.Buffer
	cli.Out = &out
	for _, args := range []string{"help", "todos list --done=false", "--meta X=x todos create --title Read", "todos update 1 --title New --done", "todos export", "todos get 1", "todos cleanup", "todos delete 1"} {
		if err := newApp().Exec(t.Context(), strings.Fields(args)...); err != nil {
			t.Error(args, err)
		}
	}
	t.Log(out.String())
	if err := newApp().Exec(t.Context(), "todos", "get", "9"); err == nil || err.Error() != "todo not found" {
		t.Error(err)
	}
}

// One command, two channels, one line. Cron really runs it.
func TestOneCommandManyChannels(t *testing.T) {
	var n atomic.Int32
	app := gowuwu.NewApp[App]()
	app.Add(func(c *gowuwu.Ctx[none]) (gowuwu.NoOutput, error) {
		if c.Channel() == "cron" {
			n.Add(1)
		}
		return nil, nil
	}).Post("/cleanup").Name("cleanup").Cron("@every 1m").Timeout(time.Second)
	synctest.Test(t, func(t *testing.T) {
		if err := app.Build(); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		j := app.Commands()
		go cronStart(ctx, j)
		time.Sleep(3*time.Minute + time.Second)
		cancel()
		synctest.Wait()
	})
	if n.Load() != 3 {
		t.Error("cron ran", n.Load())
	}
	h, _ := app.Handler()
	c, b := do(t, h, "POST", "/cleanup", "")
	want(t, c, b, 204, "")
}

// cronStart runs what cron.Jobs gives to Start.
func cronStart(ctx context.Context, cmds []*gowuwu.Command) {
	// The exported way: a whole app. Here only the hook is needed, so it's captured.
	_ = cron.Start(ctx, cmds)
}

// A third-party channel: the same two steps as cron.
type Topics[S any] struct{ gowuwu.Ext[S] }

func (t *Topics[S]) Topic(name string) *S { return t.SetCommand(topic(name)) }

type topic string

var bus map[string]func(data []byte) (string, error)

func (*Topics[S]) Extend(app *gowuwu.Group) {
	bus = map[string]func([]byte) (string, error){}
	app.Each(func(cmd *gowuwu.Command) error {
		name, ok := cmd.Find[topic]()
		if !ok {
			return nil
		}
		cmd.Expose("topic", string(name))
		bus[string(name)] = func(data []byte) (reply string, err error) {
			read := gowuwu.ReadJSON(data, cmd.Fields)
			err = cmd.Run(context.Background(), gowuwu.Request{Channel: "topic", Read: read}, func(out any) error {
				b, err := gowuwu.JSON(out)
				reply = string(b)
				return err
			})
			return
		}
		return nil
	})
}

func TestThirdPartyChannel(t *testing.T) {
	type Todo2 = Todo
	todos := &Todos{all: map[int]Todo2{}}
	app := gowuwu.NewApp[TopicApp]()
	app.Add(todos.Create).Post("/todos").Topic("todos.new")
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	reply, err := bus["todos.new"]([]byte(`{"title":"from a topic"}`))
	if err != nil || !strings.Contains(reply, "from a topic") {
		t.Error(reply, err)
	}
	if _, err := bus["todos.new"]([]byte(`{"title":""}`)); err == nil {
		t.Error("not validated")
	}
}

type TopicApp struct {
	gowuwu.App[TopicApp]
	zone.Zones[TopicApp]
	web.Routes[TopicApp]
	Topics[TopicApp]
}

// A module is a function: a rule, a value and a command, all in one, added to one group.
type Build struct{ Version string }

var buildInfo = gowuwu.NewValue(func(*gowuwu.Call) (Build, error) { return Build{"1.2"}, nil })

func version(c *gowuwu.Ctx[none]) (Build, error) { return buildInfo.Get(c) }

func TestModule(t *testing.T) {
	ErrNo := gowuwu.Forbidden("no")
	admin := func(g *gowuwu.Group) {
		g.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
			if c.Meta("Key") != "k" {
				return ErrNo
			}
			return next(c)
		})
		gowuwu.As[web.App](g).Add(version).Get("/version")
	}
	app := web.New()
	g := app.Group().Path("/admin")
	g.Handle("GET /raw", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "raw") }))
	g.Use(admin) // after a route, and it still protects it
	app.Add(ok).Get("/open")
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/admin/raw", "/admin/version"} {
		c, b := do(t, h, "GET", p, "")
		want(t, c, b, 403, "no")
	}
	c, b := do(t, h, "GET", "/admin/raw", "", "Key", "k")
	want(t, c, b, 200, "raw")
	c, b = do(t, h, "GET", "/admin/version", "", "Key", "k")
	want(t, c, b, 200, `"1.2"`)
	c, b = do(t, h, "GET", "/open", "")
	want(t, c, b, 200, "ok")
}

func stream(wait time.Duration, first error) func(*gowuwu.Ctx[none]) (gowuwu.Stream[int], error) {
	return func(c *gowuwu.Ctx[none]) (gowuwu.Stream[int], error) {
		return func(yield func(int, error) bool) {
			if first != nil {
				yield(0, first)
				return
			}
			for i := range 3 {
				if !yield(i, nil) {
					return
				}
				select {
				case <-c.Done():
					yield(0, c.Err())
					return
				case <-time.After(wait):
				}
			}
		}, nil
	}
}

func TestStreams(t *testing.T) {
	app := gowuwu.NewApp[App]()
	app.Add(stream(time.Second, nil)).Get("/slow").Name("slow").Timeout(50 * time.Millisecond)
	app.Add(stream(0, nil)).Get("/fast").Name("fast")
	app.Add(stream(0, ErrNotFound)).Get("/early").Name("early")
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	c, b := do(t, h, "GET", "/fast", "")
	want(t, c, b, 200, "0\n1\n2\n")
	c, b = do(t, h, "GET", "/slow", "")
	want(t, c, b, 200, "unexpected EOF")
	c, b = do(t, h, "GET", "/slow", "", "Accept", "text/event-stream")
	want(t, c, b, 200, "took too long")
	c, b = do(t, h, "GET", "/early", "")
	want(t, c, b, 404, "todo not found") // an error before the first item is a normal one
}

func TestUnit(t *testing.T) {
	todos := &Todos{all: map[int]Todo{}}
	todo, err := gowuwu.Test(zone.Current.With(t.Context(), time.UTC), todos.Create, NewTodo{Title: "x"})
	if err != nil || todo.Title != "x" {
		t.Error(todo, err)
	}
}

func TestInherit(t *testing.T) {
	app := gowuwu.NewApp[App]()
	g := app.Group().Path("/g").Timeout(time.Second)
	left := map[string]time.Duration{}
	look := func(name string) func(*gowuwu.Ctx[none]) (string, error) {
		return func(c *gowuwu.Ctx[none]) (string, error) {
			d, has := c.Deadline()
			if has {
				left[name] = time.Until(d).Round(time.Second)
			}
			return "", nil
		}
	}
	g.Add(look("group")).Get("/group").Name("group")
	g.Add(look("own")).Get("/own").Name("own").Timeout(time.Minute)
	g.Add(look("off")).Get("/off").Name("off").Timeout(0)
	app.Add(look("default")).Get("/default").Name("default")
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/g/group", "/g/own", "/g/off", "/default"} {
		do(t, h, "GET", p, "")
	}
	if fmt.Sprint(left) != "map[default:30s group:1s own:1m0s]" {
		t.Error(left)
	}
}

func TestMistakes(t *testing.T) {
	for name, c := range map[string]struct {
		f    func(a *App)
		want string
	}{
		"twice":               {func(a *App) { a.Add(ok).Get("/").Timeout(1).Timeout(2) }, "Timeout can't be used here, because Timeout already sets it"},
		"cron on a group":     {func(a *App) { a.Group().Path("/g").Cron("0 3 * * *").Add(ok).Get("") }, "Cron must be called on a command"},
		"name on a group":     {func(a *App) { a.Group().Path("/g").Name("x").Add(ok).Get("") }, "Name must be called on a command"},
		"cron input":          {func(a *App) { a.Add((&Todos{}).Create).Cron("0 3 * * *") }, "nothing can fill the required input"},
		"mcp stream":          {func(a *App) { a.Add((&Todos{}).Export).Get("/").MCP() }, "a stream can't be a tool"},
		"chained route":       {func(a *App) { a.Add(ok).Get("/a").Add(ok2).Get("/b") }, "use the app or a group instead"},
		"cron, mcp same name": {func(a *App) { a.Add(ok).Get("/a"); a.Add(ok).Get("/b") }, `both called "ok"`},
	} {
		app := gowuwu.NewApp[App]()
		c.f(app)
		err := app.Build()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		} else {
			t.Log(name, "=>", err)
		}
	}
}

func TestLateFailureAndPanic(t *testing.T) {
	app := web.New()
	app.Add(ok).Get("/late").Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
		if err := next(c); err != nil {
			return err
		}
		return gowuwu.Conflict("commit failed")
	})
	app.Add(func(c *gowuwu.Ctx[none]) (string, error) { panic("secret") }).Get("/panic").Name("p")
	app.Add(func(c *gowuwu.Ctx[none]) (string, error) { return "", errors.New("secret") }).Get("/secret").Name("s")
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	c, b := do(t, h, "GET", "/late", "")
	want(t, c, b, 409, "commit failed")
	for _, p := range []string{"/panic", "/secret"} {
		c, b = do(t, h, "GET", p, "")
		if c != 500 || strings.Contains(b, "secret") {
			t.Error(c, b)
		}
	}
	_ = timeout.ErrTimeout
}

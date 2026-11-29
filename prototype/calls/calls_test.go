package calls

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/auth"
	"example.com/lang"
	"example.com/trpc"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

type none = gowuwu.NoInput

type App struct {
	gowuwu.App[App]
	web.Routes[App]
	mcp.Tools[App]
	trpc.Procedures[App]
	auth.Auth[App]
	lang.Langs[App]
}

type Ctx[In any] = gowuwu.AppCtx[App, In]

func newApp() *App {
	return gowuwu.NewApp[App](auth.Config{FindUser: func(_ context.Context, token string) (auth.User, error) {
		if token == "bad" {
			return auth.User{}, auth.ErrSignIn
		}
		return auth.User{Name: token}, nil
	}})
}

func get(h http.Handler, m, p, body string, hd ...string) (int, string) {
	r := httptest.NewRequest(m, p, strings.NewReader(body))
	for i := 0; i+1 < len(hd); i += 2 {
		r.Header.Set(hd[i], hd[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code, strings.TrimSpace(w.Body.String())
}

func build(t testing.TB, app interface{ Build() error }) {
	t.Helper()
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
}

func has(t *testing.T, err error, part string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), part) {
		t.Errorf("%v, want %q", err, part)
	}
}

func logs(t *testing.T) *bytes.Buffer {
	var b bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&b, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &b
}

const inside = "commands can't call commands"

// ---- what works ---------------------------------------------------------------

type Note struct {
	Text string `validate:"required,max=5"`
}

func (n *Note) InTransform(context.Context) error { n.Text = strings.TrimSpace(n.Text); return nil }

type Notes struct{ saved []string }

func (n *Notes) Add(c *gowuwu.Ctx[Note]) (string, error) {
	n.saved = append(n.saved, c.In.Text)
	return c.In.Text, nil
}
func (n *Notes) Clear(c *gowuwu.Ctx[none]) (gowuwu.NoOutput, error) { n.saved = nil; return nil, nil }
func (n *Notes) All(c *gowuwu.Ctx[none]) (gowuwu.Stream[string], error) {
	return func(yield func(string, error) bool) {
		for _, s := range n.saved {
			if !yield(s, nil) {
				return
			}
		}
	}, nil
}

func TestCall(t *testing.T) {
	notes, ctx := &Notes{}, t.Context()
	app := gowuwu.New()
	app.Add(notes.Add)
	app.Add(notes.Clear)
	app.Add(notes.All)

	_, err := app.Call(ctx, notes.Add, Note{"early"})
	t.Log(err)
	has(t, err, "until Build has finished")
	build(t, app)

	text, err := app.Call(ctx, notes.Add, Note{" a "})
	if text != "a" || err != nil {
		t.Error(text, err)
	}
	_, err = app.Call(ctx, notes.Add, Note{"too long"})
	if e, ok := errors.AsType[*gowuwu.Error](err); !ok || e.Kind != gowuwu.KindInvalid || len(notes.saved) != 1 {
		t.Error(err, notes.saved)
	}
	items, err := app.Call(ctx, notes.All, nil)
	if err != nil {
		t.Fatal(err)
	}
	for text, err := range items {
		if text != "a" || err != nil {
			t.Error(text, err)
		}
		if _, err := app.Call(ctx, notes.Clear, nil); err != nil { // the loop is outside the command
			t.Error(err)
		}
	}
	if len(notes.saved) != 0 {
		t.Error(notes.saved)
	}
	_, err = new(gowuwu.Group).Call(ctx, notes.Add, Note{})
	has(t, err, "made by gowuwu.New or NewApp")
	broken := gowuwu.New()
	broken.Add(notes.Add)
	broken.Add(notes.Add)
	_ = broken.Build()
	_, err = broken.Call(ctx, notes.Add, Note{"x"})
	has(t, err, "both called")
	_, err = gowuwu.New().Call(ctx, notes.Add, Note{"x"})
	has(t, err, "until Build")
}

// Values set with With reach Call, under the rules, without any metadata.
func TestWithReachesCall(t *testing.T) {
	app := newApp()
	who := func(c *Ctx[none]) (string, error) {
		return fmt.Sprintf("%s %s %q", c.Ext().MustUser().Name, c.Ext().Lang(), c.Channel()), nil
	}
	app.Add(who).Name("who").SignedIn().Get("/who")
	build(t, app)
	ctx := lang.With(auth.WithUser(t.Context(), auth.User{Name: "ada"}), "it")
	if got, err := app.Call(ctx, who, nil); got != `ada it ""` || err != nil {
		t.Error(got, err)
	}
	if _, err := app.Call(t.Context(), who, nil); err != auth.ErrSignIn {
		t.Error(err)
	}
	h, _ := app.Handler()
	t.Log(get(h, "GET", "/who", "", "Authorization", "ada"))
	code, body := get(h, "GET", "/who", "")
	if code != 401 {
		t.Error(code, body)
	}
	// SignedIn documents its error
	spec, _ := app.Spec()
	if !strings.Contains(string(spec), `"401"`) {
		t.Error(string(spec))
	}
}

// ---- commands can't call commands ------------------------------------------------

func TestInside(t *testing.T) {
	ran := 0
	target := func(*gowuwu.Ctx[none]) (string, error) { ran++; return "ran", nil }
	stream := func(*gowuwu.Ctx[none]) (gowuwu.Stream[int], error) {
		return func(yield func(int, error) bool) { ran++; yield(1, nil) }, nil
	}
	app, second := newApp(), gowuwu.New()
	app.Add(target).Name("target").TRPC()
	app.Add(stream).Name("stream")
	second.Add(target).Name("target")
	call := func(ctx context.Context) error { _, err := app.Call(ctx, target, nil); return err }
	type key struct{}
	val := gowuwu.NewValue(func(c *gowuwu.Call) (int, error) { return 0, call(c) })
	var commands *gowuwu.Command

	body := map[string]func(c *gowuwu.Ctx[none]) error{
		"c": func(c *gowuwu.Ctx[none]) error { return call(c) },
		"derived": func(c *gowuwu.Ctx[none]) error {
			ctx, cancel := context.WithTimeout(context.WithValue(c, key{}, 1), time.Minute)
			defer cancel()
			return call(ctx)
		},
		"WithoutCancel": func(c *gowuwu.Ctx[none]) error { return call(context.WithoutCancel(c)) },
		"With":          func(c *gowuwu.Ctx[none]) error { return call(lang.With(c, "it")) },
		"goroutine": func(c *gowuwu.Ctx[none]) (err error) {
			var wg sync.WaitGroup
			wg.Go(func() { err = call(c) })
			wg.Wait()
			return
		},
		"another app": func(c *gowuwu.Ctx[none]) error { _, err := second.Call(c, target, nil); return err },
		"a stream":    func(c *gowuwu.Ctx[none]) error { _, err := app.Call(c, stream, nil); return err },
		"a value":     func(c *gowuwu.Ctx[none]) error { _, err := val.Get(c); return err },
		"Test":        func(c *gowuwu.Ctx[none]) error { _, err := gowuwu.Test(c, target, nil); return err },
		"InTransform": func(c *gowuwu.Ctx[none]) error { return nil }, // below
		"Command.Run": func(c *gowuwu.Ctx[none]) error {
			err := commands.Run(c, gowuwu.Request{Channel: "trpc"}, func(any) error { ran++; return nil })
			if err == nil || err.Error() != "internal error" {
				return errors.New("Run worked")
			}
			return errors.New(inside) // Run logs the real one
		},
	}
	delete(body, "InTransform")
	for name, f := range body {
		cmd := func(c *gowuwu.Ctx[none]) (string, error) { return "", f(c) }
		one := gowuwu.New()
		one.Add(cmd).Name("outer")
		build(t, one)
		if commands == nil {
			build(t, app)
			build(t, second)
			commands = app.Commands()[0]
		}
		_, err := one.Call(t.Context(), cmd, nil)
		t.Logf("%-14s %v", name, err)
		has(t, err, inside)
	}

	// a Wrap, InTransform, and a stream while it is being read
	one := gowuwu.New()
	inner := func(c *gowuwu.Ctx[calling]) (gowuwu.Stream[int], error) {
		return func(yield func(int, error) bool) {
			if yield(1, nil) {
				yield(0, call(c)) // the function has returned, but the stream is still running
			}
		}, nil
	}
	one.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
		has(t, call(c), inside)
		err := next(context.Background()) // a Wrap that loses the context doesn't hide the command
		has(t, call(c), inside)
		return err
	})
	one.Add(inner).Name("inner")
	build(t, one)
	items, err := one.Call(t.Context(), inner, calling{func(ctx context.Context) { has(t, call(ctx), inside) }})
	var last error
	for _, err := range items {
		last = err
	}
	has(t, errors.Join(err, last), inside)
	if ran != 0 {
		t.Error("ran", ran)
	}
}

type calling struct {
	F func(context.Context) `json:"-"`
}

func (in *calling) InTransform(ctx context.Context) error { in.F(ctx); return nil }

// Code that isn't in a command can always start one.
func TestOutside(t *testing.T) {
	app, seen := newApp(), []string{}
	target := func(c *Ctx[none]) (string, error) { return c.Ext().Lang(), nil }
	app.Add(target).Name("target").Get("/target").MCP().TRPC()
	note := func(where string, ctx context.Context) {
		got, err := app.Call(ctx, target, nil)
		seen = append(seen, fmt.Sprint(where, " ", got, " ", err))
	}
	app.Handle("GET /raw", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		note("handler", r.Context())
		items, _ := app.Call(r.Context(), streamed, nil)
		for range items {
			note("loop", r.Context())
		}
		fmt.Fprint(w, auth.MustUser(r.Context()).Name) // values and Must work in a handler
	})).SignedIn()
	app.Add(streamed).Name("streamed")
	app.Middleware(func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { note("middleware", r.Context()); h.ServeHTTP(w, r) })
	})
	g := app.Group().Path("/in").Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
		_, err := app.Call(c, target, nil)
		has(t, err, inside) // the same answer in every Wrap, also around a handler
		return next(c)
	})
	g.Handle("POST /mcp", app.MCPHandler())
	g.Handle("POST /trpc/", app.TRPCHandler())
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range [][4]string{
		{"POST", "/in/mcp", `{"id":1,"method":"tools/call","params":{"name":"target"}}`, `fr`},
		{"POST", "/in/trpc/target", ``, `{"result":{"data":"fr"}}`},
		{"GET", "/raw", ``, "ada"},
	} {
		code, got := get(h, x[0], x[1], x[2], "Accept-Language", "fr", "Authorization", "ada")
		t.Log(x[1], code, got)
		if code != 200 || !strings.Contains(got, x[3]) {
			t.Error(x[1], code, got)
		}
	}
	if code, _ := get(h, "GET", "/raw", ""); code != 401 {
		t.Error(code)
	}
	want := "middleware en <nil>|middleware en <nil>|middleware en <nil>|handler fr <nil>|loop fr <nil>|loop fr <nil>|middleware en <nil>"
	if got := strings.Join(seen, "|"); got != want {
		t.Error(got)
	}

	// a command's context can't start others even after its end, so timing doesn't matter
	var kept context.Context
	keep := func(c *Ctx[none]) (string, error) { kept = c; return "", nil }
	later := newApp()
	later.Add(keep).Name("keep")
	build(t, later)
	_, _ = later.Call(lang.With(t.Context(), "it"), keep, nil)
	_, err = app.Call(kept, target, nil)
	has(t, err, inside)
	if lang.Of(kept) != "it" || kept.Err() != context.Canceled {
		t.Error(lang.Of(kept), kept.Err())
	}
}

func streamed(c *gowuwu.Ctx[none]) (gowuwu.Stream[int], error) {
	return func(yield func(int, error) bool) { _ = yield(1, nil) && yield(2, nil) }, nil
}

// context.Background() hides the command, so the call works. A plain method call always does.
func TestNotDetected(t *testing.T) {
	notes := &Notes{}
	app := gowuwu.New()
	outer := func(c *gowuwu.Ctx[Note]) (string, error) {
		plain, _ := notes.Add(c) // Go gives a framework no way to see this
		got, err := app.Call(context.Background(), notes.Add, Note{"b"})
		return plain + got, err
	}
	app.Add(outer).Name("outer")
	app.Group().Wrap(func(c *gowuwu.Call, next gowuwu.Next) error { c.SetMeta("", ""); return next(c) }).Add(notes.Add)
	build(t, app)
	got, err := app.Call(t.Context(), outer, Note{"a"})
	t.Log("NOT DETECTED:", got, err)
	if got != "ab" {
		t.Error(got, err)
	}
}

// A rule that calls its own command with context.Background() must not crash the process.
func TestRecursion(t *testing.T) {
	if os.Getenv("CHILD") == "" { // a full stack would end the whole test program
		cmd := exec.Command(os.Args[0], "-test.run=^TestRecursion$", "-test.v")
		cmd.Env = append(os.Environ(), "CHILD=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%.2000s", err, out)
		}
		t.Logf("%s", out)
		return
	}
	for _, stream := range []bool{false, true} {
		app := newApp()
		user := func(*gowuwu.Ctx[none]) (string, error) { return "ada", nil }
		app.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
			if stream {
				items, err := app.Call(context.Background(), streamed, nil)
				for _, err := range items {
					return err
				}
				return err
			}
			if _, err := app.Call(context.Background(), user, nil); err != nil {
				return err
			}
			return next(c)
		})
		app.Add(user).Name("user").Get("/user")
		app.Add(streamed).Name("streamed")
		h, err := app.Handler()
		if err != nil {
			t.Fatal(err)
		}
		code, body := get(h, "GET", "/user", "")
		_, err = app.Call(t.Context(), user, nil)
		t.Log(code, body, err)
		has(t, err, "keeps calling itself")
		if code != 500 {
			t.Error(code)
		}
	}
	// with c it stops at once, also from a value that reads itself through a command
	var v *gowuwu.Value[int]
	app := gowuwu.New()
	cmd := func(c *gowuwu.Ctx[none]) (int, error) { return v.Get(c) }
	v = gowuwu.NewValue(func(c *gowuwu.Call) (int, error) { return app.Call(context.Background(), cmd, nil) })
	app.Add(cmd).Name("cmd")
	build(t, app)
	_, err := app.Call(t.Context(), cmd, nil)
	has(t, err, "keeps calling itself")
}

// Many calls at once are not recursion.
func TestManyCalls(t *testing.T) {
	app := gowuwu.New()
	start := make(chan struct{})
	slow := func(*gowuwu.Ctx[none]) (int, error) { <-start; return 1, nil }
	app.Add(slow).Name("slow")
	build(t, app)
	var wg sync.WaitGroup
	for range 1000 {
		wg.Go(func() {
			if n, err := app.Call(context.Background(), slow, nil); n != 1 || err != nil {
				t.Error(n, err)
			}
		})
	}
	time.Sleep(50 * time.Millisecond)
	close(start)
	wg.Wait()
}

// ---- Must ------------------------------------------------------------------------

func TestMust(t *testing.T) {
	app := newApp()
	var seen []string
	app.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
		err := next(c)
		seen = append(seen, fmt.Sprint(err == auth.ErrSignIn, " after"))
		return err
	})
	label := gowuwu.NewValue(func(c *gowuwu.Call) (string, error) { return auth.MustUser(c).Name + "!", nil })
	inGoroutine := func(ctx context.Context) (name string) {
		var wg sync.WaitGroup
		wg.Go(func() { name = auth.MustUser(ctx).Name })
		wg.Wait()
		return
	}
	labelG := gowuwu.NewValue(func(c *gowuwu.Call) (string, error) { return inGoroutine(c), nil })
	cases := map[string]func(c *Ctx[none]) (string, error){
		"command":            func(c *Ctx[none]) (string, error) { return c.Ext().MustUser().Name, nil },
		"function":           func(c *Ctx[none]) (string, error) { return auth.MustUser(context.WithoutCancel(c)).Name, nil },
		"value":              func(c *Ctx[none]) (string, error) { return label.Get(c) },
		"goroutine":          func(c *Ctx[none]) (string, error) { return inGoroutine(c), nil },
		"goroutine in value": func(c *Ctx[none]) (string, error) { return labelG.Get(c) },
	}
	for name, f := range cases {
		app.Add(f).Name(name)
	}
	wrapped := func(c *Ctx[none]) (string, error) { return "open", nil }
	app.Group().Wrap(func(c *gowuwu.Call, next gowuwu.Next) error { auth.MustUser(c); return next(c) }).Add(wrapped).Name("wrapped")
	handled := func(c *Ctx[none]) (string, error) { // an error of a value that isn't returned stays here
		_, err := labelG.Get(c)
		return fmt.Sprint(err), nil
	}
	app.Add(handled).Name("handled").Get("/handled")
	stream := func(c *Ctx[none]) (gowuwu.Stream[string], error) {
		return func(yield func(string, error) bool) { _ = yield("first", nil) && yield(c.Ext().MustUser().Name, nil) }, nil
	}
	app.Add(stream).Name("stream").Get("/stream")
	build(t, app)
	cases["wrapped"] = wrapped
	ada := auth.WithUser(t.Context(), auth.User{Name: "ada"})
	for name, f := range cases {
		seen = nil
		if got, err := app.Call(t.Context(), f, nil); got != "" || err != auth.ErrSignIn || fmt.Sprint(seen) != "[true after]" {
			t.Errorf("%s: %q %v %v", name, got, err, seen)
		}
		if got, err := app.Call(ada, f, nil); got == "" || err != nil {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
	if got, err := app.Call(t.Context(), handled, nil); got != "sign in first" || err != nil {
		t.Error(got, err)
	}
	read := func(ctx context.Context) (out string) {
		items, err := app.Call(ctx, stream, nil)
		for s, err := range items {
			out += fmt.Sprint(s, " ", err, "|")
		}
		return out + fmt.Sprint(err)
	}
	if got := read(t.Context()); got != "first <nil>| sign in first|<nil>" {
		t.Error(got)
	}
	if got := read(ada); got != "first <nil>|ada <nil>|<nil>" {
		t.Error(got)
	}
	h, _ := app.Handler()
	code, body := get(h, "GET", "/stream", "", "Accept", "text/event-stream")
	t.Log(code, body)
	if !strings.Contains(body, "event: error") || !strings.Contains(body, "sign in first") {
		t.Error(body)
	}
}

// A command's own error wins only when no goroutine was stopped. A stop after the end is logged.
func TestMustLate(t *testing.T) {
	log := logs(t)
	app, done := newApp(), make(chan struct{})
	late := func(c *Ctx[none]) (string, error) {
		go func() {
			defer close(done)
			time.Sleep(20 * time.Millisecond)
			c.Ext().MustUser()
			t.Error("not stopped")
		}()
		return "ok", nil
	}
	app.Add(late).Name("late")
	build(t, app)
	if got, err := app.Call(t.Context(), late, nil); got != "ok" || err != nil {
		t.Error(got, err)
	}
	<-done
	if !strings.Contains(log.String(), "after its command had ended") {
		t.Error(log)
	}
}

// Must in an iterator read with iter.Pull, which runs on its own stack.
func TestMustPull(t *testing.T) {
	app := newApp()
	cmd := func(c *Ctx[none]) (string, error) {
		for name := range pulled(func(yield func(string) bool) { yield(c.Ext().MustUser().Name) }) {
			return name, nil
		}
		return "none", nil
	}
	app.Add(cmd).Name("cmd")
	build(t, app)
	if got, err := app.Call(t.Context(), cmd, nil); err != auth.ErrSignIn {
		t.Error(got, err)
	}
}

// Unit tests don't need an app. A Must outside any command panics with a readable error.
func TestUnit(t *testing.T) {
	cmd := func(c *Ctx[Note]) (string, error) { return c.In.Text + c.Ext().MustUser().Name + c.Ext().Lang(), nil }
	ctx := auth.WithUser(t.Context(), auth.User{Name: "ada"})
	if got, err := gowuwu.Test(ctx, cmd, Note{"not validated "}); got != "not validated adaen" || err != nil {
		t.Error(got, err)
	}
	if _, err := gowuwu.Test(t.Context(), cmd, Note{}); err != auth.ErrSignIn {
		t.Error(err)
	}
	stream := func(c *Ctx[none]) (gowuwu.Stream[string], error) {
		return func(yield func(string, error) bool) { yield(c.Ext().MustUser().Name, nil) }, nil
	}
	items, err := gowuwu.Test(t.Context(), stream, nil)
	for _, e := range items {
		err = errors.Join(err, e)
	}
	if !errors.Is(err, auth.ErrSignIn) {
		t.Error(err)
	}
	if _, err := gowuwu.Test[App, none, string](ctx, nil, nil); err == nil {
		t.Error("nil command")
	}
	func() {
		defer func() { t.Log("Must without a command:", recover()) }()
		auth.MustUser(t.Context())
		t.Error("no panic")
	}()
	func() {
		defer func() { t.Log("Ext outside a command:", recover()) }()
		newApp().MustUser()
		t.Error("no panic")
	}()
}

// ---- errors, panics, retries -------------------------------------------------------

func TestPanicsAndRetry(t *testing.T) {
	log := logs(t)
	app := newApp()
	var seen error
	tries := 0
	app.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
		if seen = next(c); seen != nil && tries == 1 {
			return next(c)
		}
		return seen
	})
	boom := func(c *Ctx[none]) (string, error) { panic("secret") }
	flaky := func(c *Ctx[Note]) (string, error) {
		if tries++; tries == 1 {
			c.In.Text = "changed"
			return "", errors.New("flaky")
		}
		return c.In.Text, nil
	}
	dbErr := errors.New("db down")
	fails := func(c *Ctx[none]) (string, error) { return "", fmt.Errorf("query: %w", dbErr) }
	app.Add(boom).Name("boom").Get("/boom")
	app.Add(flaky).Name("flaky")
	app.Add(fails).Name("fails").Get("/fails")
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	code, body := get(h, "GET", "/boom", "")
	if code != 500 || strings.Contains(body, "secret") || !strings.Contains(log.String(), "secret") || !strings.Contains(log.String(), "TestPanicsAndRetry") {
		t.Error(code, body, log)
	}
	has(t, seen, "panic: secret") // Wraps see it, with its stack
	if got, err := app.Call(t.Context(), flaky, Note{"a"}); got != "a" || err != nil {
		t.Error("a retry starts from the same input:", got, err)
	}
	if _, err := app.Call(t.Context(), fails, nil); !errors.Is(err, dbErr) { // Go code gets the real error
		t.Error(err)
	}
	if code, body = get(h, "GET", "/fails", ""); code != 500 || strings.Contains(body, "db") {
		t.Error(code, body)
	}
}

// The body of the caller's loop isn't part of the command.
func TestLoopBody(t *testing.T) {
	app := gowuwu.New()
	ends := 0
	app.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error { defer func() { ends++ }(); return next(c) })
	app.Add(streamed).Name("streamed")
	build(t, app)
	items, _ := app.Call(t.Context(), streamed, nil)
	func() {
		defer func() {
			if r := recover(); r != "mine" {
				t.Error(r)
			}
		}()
		for range items {
			panic("mine")
		}
	}()
	for range items {
		break
	}
	sum := 0
	for n, err := range items {
		if sum += n; err != nil {
			t.Error(err)
		}
	}
	if ends != 3 || sum != 3 {
		t.Error(ends, sum)
	}
}

// A rule that fails after a handler has answered can't add a second reply.
func TestLateRule(t *testing.T) {
	logs(t)
	app := web.New()
	app.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error { _ = next(c); return gowuwu.Conflict("late") })
	app.Handle("GET /done", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := w.(http.Flusher); !ok {
			t.Error("no Flusher")
		}
		if _, ok := w.(http.Hijacker); !ok {
			t.Error("no Hijacker")
		}
		fmt.Fprint(w, "whole reply")
	}))
	app.Handle("GET /silent", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(h)
	defer s.Close()
	for path, want := range map[string]string{"/done": "EOF", "/silent": "409"} {
		res, err := http.Get(s.URL + path)
		got := fmt.Sprint(err)
		if err == nil {
			b, err := io.ReadAll(res.Body)
			res.Body.Close()
			got = fmt.Sprint(res.StatusCode, string(b), err)
		}
		t.Log(path, got)
		if !strings.Contains(got, want) || strings.Contains(got, "late") != (path == "/silent") {
			t.Error(path, got)
		}
	}
}

// ---- cost -------------------------------------------------------------------------

func BenchmarkMethod(b *testing.B) {
	p := new(plus)
	c := &gowuwu.Ctx[pair]{In: pair{1, 2}}
	for b.Loop() {
		_, _ = p.Sum(c)
	}
}

type pair struct{ A, B int }
type plus struct{ n int }

func (p *plus) Sum(c *gowuwu.Ctx[pair]) (int, error) { return p.n + c.In.A + c.In.B, nil }
func (p *plus) SumApp(c *Ctx[pair]) (int, error)     { return p.n + c.In.A + c.In.B, nil }
func (p *plus) SumUser(c *Ctx[pair]) (int, error)    { return len(c.Ext().MustUser().Name), nil }

func benchApp(b *testing.B, n int) (*App, *plus) {
	app, p := newApp(), new(plus)
	app.Add(p.Sum)
	app.Add(p.SumApp)
	app.Add(p.SumUser).SignedIn()
	for i := range n {
		app.Add(new(plus).Sum).Name(fmt.Sprint("x", i))
	}
	build(b, app)
	b.ReportAllocs()
	return app, p
}

func BenchmarkCall(b *testing.B) {
	app, p := benchApp(b, 0)
	for b.Loop() {
		if _, err := app.Call(b.Context(), p.Sum, pair{1, 2}); err != nil {
			b.Fatal(err)
		}
	}
}
func BenchmarkCallAppCtx(b *testing.B) {
	app, p := benchApp(b, 0)
	for b.Loop() {
		_, _ = app.Call(b.Context(), p.SumApp, pair{1, 2})
	}
}
func BenchmarkCallMustUserSignedIn(b *testing.B) {
	app, p := benchApp(b, 0)
	ctx := auth.WithUser(b.Context(), auth.User{Name: "ada"})
	for b.Loop() {
		if _, err := app.Call(ctx, p.SumUser, pair{1, 2}); err != nil {
			b.Fatal(err)
		}
	}
}
func BenchmarkCallMustUserStopped(b *testing.B) {
	app, p := benchApp(b, 0)
	for b.Loop() {
		_, _ = app.Call(b.Context(), p.SumUser, pair{1, 2})
	}
}
func BenchmarkCall100InstancesOfOneMethod(b *testing.B) {
	app, p := benchApp(b, 100)
	for b.Loop() {
		_, _ = app.Call(b.Context(), p.Sum, pair{1, 2})
	}
}

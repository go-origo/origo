package main

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/timeout"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/web"
)

var errDeny = gowuwu.Forbidden("denied")

func deny(c *gowuwu.Call, next gowuwu.Next) error { return errDeny }

type none = gowuwu.NoInput

// ---- rules can't be skipped -------------------------------------------------

type counter struct{ n int }

func (x *counter) Protected(c *gowuwu.Ctx[TodoID]) (int, error) { x.n++; return x.n, nil }

func TestRules(t *testing.T) {
	x := &counter{}
	app := web.New()
	app.Group().Wrap(deny).Add(x.Protected)
	build(t, app)
	if _, err := app.Call(t.Context(), x.Protected, TodoID{1}); err != errDeny || x.n != 0 {
		t.Error(err, x.n)
	}

	// Nothing runs before Build, so a later rule can't be missed.
	app = web.New()
	app.Add(version)
	if got, err := app.Call(t.Context(), version, nil); got != "" || err == nil || !strings.Contains(err.Error(), "until Build has finished") {
		t.Error(got, err)
	}
	app.Wrap(deny)
	build(t, app)
	if _, err := app.Call(t.Context(), version, nil); err != errDeny {
		t.Error(err)
	}
	// Build froze the app, so a rule can't come too late and be ignored.
	func() {
		defer func() {
			r := fmt.Sprint(recover())
			t.Log(r)
			if !strings.Contains(r, "the app was built at help_test.go") {
				t.Error(r)
			}
		}()
		app.Wrap(deny)
	}()

	// An app with errors runs nothing.
	app = web.New()
	app.Add(version)
	app.Add(version)
	_ = app.Build()
	if _, err := app.Call(t.Context(), version, nil); err == nil || !strings.Contains(err.Error(), "both called") {
		t.Error(err)
	}

	// Not even when someone recovers a panic from Build.
	app = web.New()
	app.Add(version)
	app.Each(func(*gowuwu.Command) error { panic("broken extension") })
	app.Wrap(deny) // never reached
	func() { defer func() { recover() }(); _ = app.Build() }()
	_, err := app.Call(t.Context(), version, nil)
	t.Log(err)
	if err == nil || !strings.Contains(err.Error(), "until Build has finished") {
		t.Error(err)
	}

	// Calling a command while the app is being built doesn't hang.
	app = web.New()
	app.Add(version)
	app.Each(func(cmd *gowuwu.Command) error {
		if err := cmd.Run(t.Context(), gowuwu.Request{}, func(any) error { return nil }); err == nil {
			t.Error("Run worked before the app was built")
		}
		_, err := app.Call(t.Context(), version, nil)
		return err
	})
	err = app.Build()
	t.Log(err)
	if err == nil || !strings.Contains(err.Error(), "until Build has finished") {
		t.Error(err)
	}

	// Commands can't be changed later through a *Command that an extension kept.
	app = web.New()
	var kept *gowuwu.Command
	app.Add(version)
	app.Each(func(c *gowuwu.Command) error { kept = c; return nil })
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() { t.Log(recover()) }()
		kept.Wrap(deny)
		t.Error("no panic")
	}()
}

// Middleware, Wrap and groups also protect plain handlers, at any depth.
func TestRawIsProtected(t *testing.T) {
	order := ""
	mark := func(s string) func(http.Handler) http.Handler {
		return func(h http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { order += s; h.ServeHTTP(w, r) })
		}
	}
	for depth := range 9 {
		app := web.New()
		app.Middleware(mark("1"), mark("2"))
		g := app.Group().Path("/x")
		for range depth {
			g = g.Group()
		}
		admin := g.Group().Path("/admin").Wrap(deny).Middleware(mark("3"))
		admin.Handle("GET /raw", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("it ran") }))
		admin.Group().Path("/deep").Add(version).Get("")
		g.Handle("GET /open", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "open") }))
		h, err := app.Handler()
		if err != nil {
			t.Fatal(err)
		}
		order = ""
		req(t, h, 403, "denied", "GET", "/x/admin/raw", "")
		if order != "123" {
			t.Error(order)
		}
		req(t, h, 403, "denied", "GET", "/x/admin/deep", "")
		req(t, h, 200, "open", "GET", "/x/open", "")
		req(t, h, 405, "", "POST", "/x/open", "")
	}
}

// ---- concurrency, for -race -------------------------------------------------

// ---- timeouts and Go calls --------------------------------------------------

type TimedApp struct {
	gowuwu.App[TimedApp]
	timeout.Timeouts[TimedApp]
}

func TestTimeoutInGo(t *testing.T) {
	slow := func(c *gowuwu.Ctx[none]) (gowuwu.NoOutput, error) { <-c.Done(); return nil, c.Err() }
	app := gowuwu.NewApp[TimedApp]()
	app.Add(slow).Name("slow").Timeout(time.Millisecond)
	build(t, app)
	if _, err := app.Call(t.Context(), slow, nil); err != timeout.ErrTimeout {
		t.Error(err)
	}
}

// Commands, channels and Build at the same time.
func TestRace(t *testing.T) {
	for range 30 {
		app := empty()
		app.Use(logCalls)
		todos := &Todos{OpenDB()}
		app.Add(todos.List).Get("/todos")
		app.Add(todos.Export)
		build(t, app)
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				switch i % 3 {
				case 0:
					if l, err := app.Call(t.Context(), todos.List, ListTodos{}); len(l) != 1 || err != nil {
						t.Error(l, err)
					}
				case 1:
					items, err := app.Call(t.Context(), todos.Export, nil)
					for _, e := range items {
						err = errors.Join(err, e)
					}
					if err != nil {
						t.Error(err)
					}
				default:
					h, err := app.Handler()
					if err != nil {
						t.Error(err)
						return
					}
					req(t, h, 200, "Buy milk", "GET", "/todos", "")
				}
			})
		}
		wg.Wait()
	}
}

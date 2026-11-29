package shop

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"example.com/audit"
	"example.com/auth"
	"example.com/lang"
	"example.com/zone"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/web"
	"shop/app"
	"shop/todos"
)

type none = gowuwu.NoInput

func get(h http.Handler, method, path, body string, head ...string) (int, string) {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(head); i += 2 {
		r.Header.Set(head[i], head[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code, strings.TrimSpace(w.Body.String())
}

func run(t *testing.T, f func(c *gowuwu.Ctx[none]) (string, error)) (int, string) {
	t.Helper()
	x := web.New()
	x.Add(f).Get("/").Name("x")
	h, err := x.Handler()
	if err != nil {
		t.Fatal(err)
	}
	return get(h, "GET", "/", "")
}

var finds atomic.Int32

func find(ctx context.Context, token string) (auth.User, error) {
	finds.Add(1)
	if token == "db-down" {
		return auth.User{}, errors.New("secret: db down")
	}
	return auth.User{Name: token}, nil
}

func newApp(t *testing.T) (*app.App, http.Handler) {
	var td todos.Todos
	rome, _ := time.LoadLocation("Europe/Rome")
	a := gowuwu.NewApp[app.App](auth.Config{FindUser: find})
	a.Group().Path("/todos").DefaultZone(rome).Timeout(time.Second).Add(td.Create).Post("").SignedIn()
	a.Add(td.Hello).Get("/hello")
	a.Add(td.Count).Get("/count").SignedIn()
	a.Add(audit.WhoAmI).Get("/whoami") // a third-party command
	a.Each(func(c *gowuwu.Command) error { c.Expose("test", c.Name); return nil })
	h, err := a.Handler()
	if err != nil {
		t.Fatal(err)
	}
	return a, h
}

func TestThree(t *testing.T) {
	a, h := newApp(t)
	finds.Store(0)
	for _, x := range []struct {
		m, p, b string
		head    []string
		code    int
		want    string
	}{
		{"POST", "/todos", `{"title":"Milk"}`, []string{"Authorization", "ada", "Accept-Language", "it"}, 200, `{"title":"Milk","lang":"it","zone":"Europe/Rome","by":"ada"}`},
		{"POST", "/todos", `{`, nil, 401, "sign in first"},
		{"POST", "/todos", `{"title":"x","lang":"xx"}`, []string{"Authorization", "ada"}, 400, "lang"},
		{"GET", "/hello", "", nil, 200, "hello (en)"},
		{"GET", "/count", "", nil, 401, "sign in first"},
		{"GET", "/count", "", []string{"Authorization", "db-down"}, 500, ""},
		{"GET", "/whoami", "", []string{"Authorization", "ada", "Accept-Language", "it"}, 200, "ada@it"},
		{"GET", "/whoami", "", nil, 401, "sign in first"},
	} {
		code, body := get(h, x.m, x.p, x.b, x.head...)
		t.Log(x.m, x.p, code, body)
		if code != x.code || !strings.Contains(body, x.want) || strings.Contains(body, "secret") {
			t.Errorf("want %d %s", x.code, x.want)
		}
	}
	if finds.Load() != 4 { // once per call with a token, including guard + command
		t.Error("FindUser ran", finds.Load())
	}
	for _, c := range a.Commands() {
		has := false
		for _, e := range c.Errors {
			has = has || e == auth.ErrSignIn
		}
		if has != (c.Name == "todos.create" || c.Name == "todos.count") {
			t.Error("docs:", c.Name, has)
		}
	}
}

// No headers: values work, and Go code can give the ones it already knows.
func TestFromGo(t *testing.T) {
	a, _ := newApp(t)
	byName := map[string]*gowuwu.Command{}
	for _, c := range a.Commands() {
		byName[c.Name] = c
	}
	call := func(ctx context.Context, name, in string) (got any, err error) {
		cmd := byName[name]
		read := gowuwu.ReadJSON([]byte(in), cmd.Fields)
		err = cmd.Run(ctx, gowuwu.Request{Channel: "test", Read: read}, func(v any) error { got = v; return nil })
		return
	}
	got, err := call(t.Context(), "todos.hello", `{}`)
	t.Log(got, err)
	if got != "hello (en)" {
		t.Error(got, err)
	}
	if _, err := call(t.Context(), "todos.create", `{"title":"Tea"}`); !errors.Is(err, auth.ErrSignIn) {
		t.Error(err)
	}
	finds.Store(0)
	ctx := auth.WithUser(t.Context(), auth.User{Name: "cron"})
	got, err = call(ctx, "todos.create", `{"title":"Tea"}`)
	t.Log(got, err)
	if got != (todos.Todo{Title: "Tea", Lang: "en", Zone: "Europe/Rome", By: "cron"}) || finds.Load() != 0 {
		t.Error(got, err)
	}
	if _, err := call(ctx, "todos.create", `{"title":""}`); err == nil {
		t.Error("not validated")
	}
	if got, err = call(ctx, "whoAmI", `{}`); got != "cron@en" { // a value that depends on it
		t.Log(byName)
		t.Error(got, err)
	}
}

// With, inside a call: only below, dependents follow, nested commands keep it.
func TestWith(t *testing.T) {
	a := gowuwu.NewApp[app.App](auth.Config{FindUser: find})
	above, after := "", ""
	g := a.Group().Path("/as")
	g.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
		above, _ = audit.Label.Get(c) // computed before With
		err := next(auth.WithUser(c, auth.User{Name: "root"}))
		after, _ = audit.Label.Get(c)
		return err
	})
	g.Add(func(c *app.Ctx[none]) (string, error) {
		u, err := c.Ext().User()
		derived, cancel := context.WithCancel(c)
		defer cancel()
		return u.Name + " " + audit.Line(derived) + " " + audit.Line(lang.With(derived, "fr")), err
	}).Get("").Name("as")
	h, err := a.Handler()
	if err != nil {
		t.Fatal(err)
	}
	_, body := get(h, "GET", "/as", "", "Authorization", "ada")
	t.Log(above, "|", body, "|", after)
	if body != `"root root@en root@fr"` && body != "root root@en root@fr" || above != "ada@en" || after != "ada@en" {
		t.Error("wrong")
	}
}

func TestThirdPartyUnit(t *testing.T) {
	ctx := lang.With(auth.WithUser(t.Context(), auth.User{Name: "ada"}), "it")
	if s, err := gowuwu.Test(ctx, audit.WhoAmI, nil); s != "ada@it" || err != nil {
		t.Error(s, err)
	}
	// the same user through both doors
	_, _ = gowuwu.Test(auth.WithUser(t.Context(), auth.User{Name: "ada"}), func(c *app.Ctx[none]) (string, error) {
		u, _ := c.Ext().User()
		v := auth.MustUser(c)
		if u.Name != "ada" || v.Name != "ada" {
			t.Error(u, v)
		}
		return "", nil
	}, nil)
	// plain context, no command
	_, err := audit.Label.Get(t.Context())
	t.Log(err)
	if err == nil {
		t.Error("silent")
	}
}

func TestConcurrent(t *testing.T) {
	var n atomic.Int32
	v := gowuwu.NewValue(func(*gowuwu.Call) (int, error) { n.Add(1); time.Sleep(5 * time.Millisecond); return 7, nil })
	code, _ := run(t, func(c *gowuwu.Ctx[none]) (string, error) {
		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() {
				if x, err := v.Get(c); x != 7 || err != nil {
					t.Error(x, err)
				}
			})
		}
		wg.Wait()
		ctx, cancel := context.WithCancel(c)
		cancel()
		if x, err := v.Get(ctx); x != 7 { // a ready value wins
			t.Error(x, err)
		}
		return "", nil
	})
	if code != 200 || n.Load() != 1 {
		t.Error(code, n.Load())
	}
	slow := func() *gowuwu.Value[int] {
		return gowuwu.NewValue(func(*gowuwu.Call) (int, error) { time.Sleep(100 * time.Millisecond); return 1, nil })
	}
	x, y := slow(), slow()
	run(t, func(c *gowuwu.Ctx[none]) (string, error) {
		start := time.Now()
		var wg sync.WaitGroup
		wg.Go(func() { x.Get(c) })
		wg.Go(func() { y.Get(c) })
		wg.Wait()
		t.Log("two unrelated 100ms values:", time.Since(start).Round(10*time.Millisecond))
		return "", nil
	})
	var vals []*gowuwu.Value[int]
	for range 50 {
		vals = append(vals, gowuwu.NewValue(func(*gowuwu.Call) (int, error) { return 1, nil }))
	}
	sum := gowuwu.NewValue(func(c *gowuwu.Call) (int, error) {
		var wg sync.WaitGroup
		var n atomic.Int32
		for _, v := range vals {
			wg.Go(func() { i, _ := v.Get(c); n.Add(int32(i)) })
		}
		wg.Wait()
		return int(n.Load()), nil
	})
	for range 20 {
		run(t, func(c *gowuwu.Ctx[none]) (string, error) {
			if n, err := sum.Get(c); n != 50 {
				t.Error(n, err)
			}
			return "", nil
		})
	}
}

func TestPanicAndOuterC(t *testing.T) {
	v := gowuwu.NewValue(func(*gowuwu.Call) (int, error) { panic("boom") })
	inner := gowuwu.NewValue(func(*gowuwu.Call) (int, error) { return 1, nil })
	run(t, func(c *gowuwu.Ctx[none]) (string, error) {
		var wg sync.WaitGroup
		wg.Go(func() { v.Get(c) })
		wg.Wait()
		_, err := v.Get(c)
		if err == nil || !strings.Contains(err.Error(), "boom") {
			t.Error(err)
		}
		outer := gowuwu.NewValue(func(*gowuwu.Call) (int, error) { return inner.Get(c) })
		if n, err := outer.Get(c); n != 1 {
			t.Error(n, err)
		}
		return "", nil
	})
}

func TestCycles(t *testing.T) {
	done := make(chan int)
	go func() {
		var a, b, w *gowuwu.Value[int]
		a = gowuwu.NewValue(func(c *gowuwu.Call) (int, error) { time.Sleep(5 * time.Millisecond); return b.Get(c) })
		b = gowuwu.NewValue(func(c *gowuwu.Call) (int, error) { time.Sleep(5 * time.Millisecond); return a.Get(c) })
		w = gowuwu.NewValue(func(c *gowuwu.Call) (int, error) { return w.Get(lang.With(c, "x")) })
		run(t, func(c *gowuwu.Ctx[none]) (string, error) {
			_, err := a.Get(c)
			t.Log("one goroutine:", err)
			_, err2 := w.Get(c)
			t.Log("through With:", err2)
			if err == nil || err2 == nil {
				t.Error("no error")
			}
			return "", nil
		})
		run(t, func(c *gowuwu.Ctx[none]) (string, error) {
			var wg sync.WaitGroup
			var ea, eb error
			wg.Go(func() { _, ea = a.Get(c) })
			wg.Go(func() { _, eb = b.Get(c) })
			wg.Wait()
			t.Log("two goroutines:", ea, "|", eb)
			if ea == nil || eb == nil {
				t.Error("no error")
			}
			return "", nil
		})
		done <- 1
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("deadlock")
	}
}

func TestStreamAndErrorOnce(t *testing.T) {
	a := gowuwu.NewApp[app.App](auth.Config{FindUser: find})
	a.Add(func(c *app.Ctx[none]) (gowuwu.Stream[string], error) {
		return func(yield func(string, error) bool) { yield(c.Ext().Lang(), nil) }, nil
	}).Get("/s").Name("s")
	a.Add(func(c *app.Ctx[none]) (string, error) {
		_, e1 := c.Ext().User()
		_, e2 := c.Ext().User()
		if e1 == nil || e1 != e2 {
			t.Error(e1, e2)
		}
		return "", e1
	}).Get("/e").Name("e")
	h, _ := a.Handler()
	if _, b := get(h, "GET", "/s", "", "Accept-Language", "it"); !strings.Contains(b, "it") {
		t.Error(b)
	}
	finds.Store(0)
	if code, b := get(h, "GET", "/e", "", "Authorization", "db-down"); code != 500 || finds.Load() != 1 {
		t.Error(code, b, finds.Load())
	}
}

// ---- boot -------------------------------------------------------------------

type Small struct {
	gowuwu.App[Small]
	web.Routes[Small]
	lang.Langs[Small]
}

type Worker struct { // other channels, the same values
	gowuwu.App[Worker]
	web.Routes[Worker]
	lang.Langs[Worker]
	auth.Auth[Worker]
	zone.Zones[Worker]
}

// Two authors share a Go type (string), as a value on c with different names.
type Regions[S any] struct{ gowuwu.Ext[S] }

var region = gowuwu.NewValue(func(*gowuwu.Call) (string, error) { return "eu", nil })

func (r Regions[S]) Region() string { s, _ := region.Get(r.Ctx()); return s }

type Same struct {
	gowuwu.App[Same]
	web.Routes[Same]
	lang.Langs[Same]
	Regions[Same]
}

type Leaks[S any] struct{ gowuwu.Ext[S] }

func (Leaks[S]) Leak() *S { return nil }

type Leaky struct {
	gowuwu.App[Leaky]
	web.Routes[Leaky]
	Leaks[Leaky]
}

func TestBoot(t *testing.T) {
	var td todos.Todos
	boot := func(want string, b interface{ Handler() (http.Handler, error) }) {
		t.Helper()
		_, err := b.Handler()
		t.Log("\n", err)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("want %q", want)
		}
	}
	s := gowuwu.NewApp[Small]()
	s.Add(td.Create).Post("/todos")
	boot("auth.Auth", s)

	w := gowuwu.NewApp[Worker](auth.Config{FindUser: find})
	w.Add(td.Create).Post("/todos")
	boot("", w)
	h, _ := w.Handler()
	t.Log(get(h, "POST", "/todos", `{"title":"a"}`, "Authorization", "ada"))

	n := gowuwu.NewApp[app.App]()
	n.Add(td.Hello).Get("/hello")
	boot("FindUser", n)

	x := gowuwu.NewApp[Same]()
	x.Add(func(c *gowuwu.AppCtx[Same, none]) (string, error) { return c.Ext().Lang() + c.Ext().Region(), nil }).Get("/").Name("x")
	boot("", x)
	h, _ = x.Handler()
	if _, b := get(h, "GET", "/", ""); !strings.Contains(b, "eneu") {
		t.Error(b)
	}
	boot("must be a pointer", gowuwu.NewApp[Leaky]())

	func() {
		defer func() { t.Log("value read on the app:", recover()) }()
		w.Lang()
	}()
	// a third-party command whose value package isn't in App: no boot error
	third := web.New()
	third.Add(audit.WhoAmI).Get("/")
	boot("", third)
	h, _ = third.Handler()
	code, body := get(h, "GET", "/", "", "Authorization", "ada")
	t.Log("package not in App:", code, body)
}

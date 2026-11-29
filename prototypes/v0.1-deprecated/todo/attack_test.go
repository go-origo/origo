package main

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/web"
)

var errDeny = gowuwu.Forbidden("denied")

func deny(c *gowuwu.Call, next gowuwu.Next) error { return errDeny }
func pass(c *gowuwu.Call, next gowuwu.Next) error { return next(c) }

type Who struct{ Name string }

var who = gowuwu.NewValue(func(*gowuwu.Call) (Who, error) { return Who{"server"}, nil })

type nested struct {
	By    string
	Audit struct{ Who }
}

func showWho(c *gowuwu.Ctx[nested]) (string, error) {
	w, err := who.Get(c)
	return "ctx=" + w.Name, err
}

type edit struct {
	ID    int
	Title string
}

func edit1(c *gowuwu.Ctx[edit]) (string, error) { return fmt.Sprint(c.In.ID), nil }
func edit2(c *gowuwu.Ctx[edit]) (string, error) { return fmt.Sprint(c.In.ID), nil }

type amb struct {
	OrgID  string
	Org_ID string
}

func ambig(c *gowuwu.Ctx[amb]) (string, error) { return c.In.OrgID, nil }

type Comment struct {
	Text    string
	Replies []Comment
}

func comment(c *gowuwu.Ctx[Comment]) (string, error) { return "", nil }

type Stateful struct {
	gowuwu.App[Stateful]
	web.Routes[Stateful]
	Prefix string
}

func report(t *testing.T, name string, app interface {
	Handler() (http.Handler, error)
}) http.Handler {
	h, err := app.Handler()
	t.Logf("%-28s boot: %v", name, err)
	return h
}

func TestAttacks(t *testing.T) {
	for depth := range 9 {
		app := web.New()
		g := app.Wrap(pass)
		for range depth {
			g = g.Group().Wrap(pass)
		}
		admin := g.Group().Path("/admin").Wrap(deny)
		public := g.Group().Path("/public").Wrap(pass)
		admin.Add(ok).Get("/x")
		admin.Group().Path("/deep").Wrap(pass).Add(ok2).Get("")
		admin.Handle("GET /raw", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		public.Add(ok).Get("/y").Name("y")
		h, err := app.Handler()
		if err != nil {
			t.Fatal(err)
		}
		for p, want := range map[string]int{"/admin/x": 403, "/admin/deep": 403, "/admin/raw": 403, "/public/y": 200} {
			if c, b := do(t, h, "GET", p, ""); c != want {
				t.Errorf("depth %d %s: %d %s", depth, p, c, b)
			}
		}
	}

	{
		app := web.New()
		app.Add(showWho).Post("/who")
		h := report(t, "client sets typed value", app)
		if h != nil {
			c, b := do(t, h, "POST", "/who", `{"by":"x","audit":{"name":"root"}}`)
			t.Log("   ->", c, b)
			c, b = do(t, h, "POST", "/who", `{"by":"x","who":{"name":"root"}}`)
			t.Log("   ->", c, b)
		}
	}
	{
		app := web.New()
		app.Add(edit1).Put("/a/{id}")
		app.Add(edit2).Post("/a")
		report(t, "same input, id moves to body", app)
	}
	{
		app := web.New()
		app.Add(ambig).Get("/{org_id}")
		report(t, "ambiguous path field", app)
	}
	{
		app := gowuwu.NewApp[Stateful]()
		app.Prefix = "v1"
		g := app.Group().Path("/g")
		g.Add(ok).Get("")
		report(t, fmt.Sprintf("app field in group=%q", g.Prefix), app)
	}
	{
		app := gowuwu.NewApp[App]()
		app.Add(comment).Post("/c").MCP()
		app.Handle("POST /mcp", app.MCPHandler())
		if h := report(t, "recursive MCP input", app); h != nil {
			c, b := do(t, h, "POST", "/mcp", `{"id":1,"method":"tools/list"}`)
			t.Log("   ->", c, len(b), "bytes")
		}
	}
	{
		app := web.New()
		app.Add(ok).Get("/a")
		report(t, "late change", app)
		func() {
			defer func() { t.Log("   -> panic:", recover()) }()
			app.Add(ok2).Get("/late")
		}()
	}
	{
		app := gowuwu.NewApp[App]()
		app.Add(ok).Get("/a").Timeout(5)
		report(t, "timeout without a unit", app)
	}
	{
		app := web.New()
		app.Middleware(func(h http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer func() { recover() }()
				h.ServeHTTP(w, r)
			})
		})
		app.Add(stream(time.Millisecond, nil)).Get("/s").Name("s").Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
			if err := next(c); err != nil {
				return err
			}
			return errDeny
		})
		if h := report(t, "recover hides broken stream", app); h != nil {
			c, b := do(t, h, "GET", "/s", "")
			t.Logf("   -> %d %q", c, b)
		}
	}
}

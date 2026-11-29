package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"example.com/auth"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

func TestConfig(t *testing.T) {
	find := OpenDB().FindUser
	for _, c := range []struct {
		name, want string
		err        error
	}{
		{"ok", "", gowuwu.NewApp[App](auth.Config{FindUser: find}).Build()},
		{"missing", "config_test.go:24: NewApp needs auth.Config{FindUser: ...}", gowuwu.NewApp[App]().Build()},
		{"not in App", "no extension in web.App uses auth.Config", web.New(auth.Config{FindUser: find}).Build()},
		{"twice", "web.Config is passed twice", gowuwu.NewApp[App](auth.Config{FindUser: find}, web.Config{}, web.Config{}).Build()},
		{"nil", "a config is nil", gowuwu.NewApp[App](auth.Config{FindUser: find}, nil).Build()},
		{"pointer", "no extension in main.App uses *web.Config", gowuwu.NewApp[App](auth.Config{FindUser: find}, &web.Config{}).Build()},
	} {
		if c.want == "" && c.err != nil || c.want != "" && (c.err == nil || !strings.Contains(c.err.Error(), c.want)) {
			t.Errorf("%s: %v", c.name, c.err)
		}
		t.Log(c.name, "=>", c.err)
	}
}

func me(c *Ctx[none]) (string, error) { return c.Ext().MustUser().Name, nil }

// Two apps at the same time, each with its own config.
func TestTwoConfigs(t *testing.T) {
	as := func(name string) *App {
		app := gowuwu.NewApp[App](web.Config{Title: name}, auth.Config{FindUser: func(context.Context, string) (auth.User, error) {
			return auth.User{Name: name}, nil
		}})
		app.Add(me).Get("/me")
		return app
	}
	for _, name := range []string{"one", "two"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := as(name)
			h, err := app.Handler()
			if err != nil {
				t.Fatal(err)
			}
			for range 50 {
				r, w := httptest.NewRequest("GET", "/me", nil), httptest.NewRecorder()
				r.Header.Set("Authorization", "x")
				h.ServeHTTP(w, r)
				if !strings.Contains(w.Body.String(), name) {
					t.Fatal(w.Code, w.Body)
				}
			}
			if spec, _ := app.Spec(); !strings.Contains(string(spec), `"title":"`+name+`"`) {
				t.Error(string(spec))
			}
		})
	}
}

// A mounted channel runs each command's rules once, and keeps its own error format.
func TestMount(t *testing.T) {
	var finds, wraps, around atomic.Int32
	app := gowuwu.NewApp[App](auth.Config{FindUser: func(_ context.Context, token string) (auth.User, error) {
		finds.Add(1)
		return auth.User{Name: token}, nil
	}})
	app.SignedIn().Wrap(func(c *gowuwu.Call, next gowuwu.Next) error { wraps.Add(1); return next(c) })
	app.Add(me).MCP(mcp.ReadOnly).TRPC()
	g := app.Group().Path("/api").Middleware(count(&around))
	g.Mount("POST /mcp", app.MCPHandler())
	g.Mount("POST /trpc/", app.TRPCHandler())
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	call := func(path, body, token string) string {
		r, w := httptest.NewRequest("POST", path, strings.NewReader(body)), httptest.NewRecorder()
		if token != "" {
			r.Header.Set("Authorization", token)
		}
		h.ServeHTTP(w, r)
		return w.Body.String()
	}
	const tool = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"me","arguments":{}}}`
	const badTool = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"me","arguments":{"x":1}}}`
	for _, c := range [][4]string{
		{"/api/trpc/me", "", "ada", `"data":"ada"`},
		{"/api/mcp", tool, "ada", `ada`},
	} {
		finds.Store(0)
		wraps.Store(0)
		if got := call(c[0], c[1], c[2]); !strings.Contains(got, c[3]) || finds.Load() != 1 || wraps.Load() != 1 {
			t.Error(c[0], got, "lookups", finds.Load(), "wraps", wraps.Load())
		}
	}
	for _, c := range [][3]string{
		{"/api/trpc/me", "", `{"error":{"message":"sign in first"}}`},
		{"/api/mcp", tool, `"isError":true`},
		{"/api/mcp", badTool, "sign in first"}, // rules run before the input is read
	} {
		if got := call(c[0], c[1], ""); !strings.Contains(got, c[2]) || strings.Contains(got, "not a known field") {
			t.Error(c[0], got)
		}
	}
	if around.Load() != 5 {
		t.Error("middleware ran", around.Load())
	}
}

func count(n *atomic.Int32) func(http.Handler) http.Handler {
	return func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.Add(1); h.ServeHTTP(w, r) })
	}
}

package origo

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

type taggedConfig struct{ Tag string }

// taggedModule adds an HTTP middleware to the apps that set its Tag.
var taggedModule = Register(Module[taggedConfig, string]{
	Name:  "tagged",
	Start: func(c taggedConfig) (string, error) { return c.Tag, nil },
	Middleware: func(tag string) func(http.Handler) http.Handler {
		if tag == "" {
			return nil
		}
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Add("X-Order", "module")
				next.ServeHTTP(w, r)
			})
		}
	},
})

// HTTP middleware, the module's and the app's, and mounted handlers reach the
// app's modules and clock through the request context, also on a WebSocket handshake.
func TestHTTPMiddlewareReachesTheApp(t *testing.T) {
	frozen := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	var seen []string
	check := func(where string, ctx context.Context) {
		tag, err := taggedModule.From(ctx)
		if err != nil || tag != "v1" || !core.Now(ctx).Equal(frozen) {
			t.Errorf("%s: From = %q, %v, Now = %s", where, tag, err, core.Now(ctx))
		}
		seen = append(seen, where)
	}
	outer := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			check("middleware "+r.URL.Path, r.Context())
			w.Header().Add("X-Order", "app")
			next.ServeHTTP(w, r)
		})
	}
	mount := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { check("mount", r.Context()) })
	for _, middleware := range [][]func(http.Handler) http.Handler{nil, {outer}} {
		seen = nil
		own := slices.Clip(middleware)
		a, err := New(Options[core.App]{
			Env: NewEnv(nil),
			Config: Config{
				Channels: []core.Channel{
					web.New(web.Config{Middleware: own, Mounts: []web.Mount{{Path: "/raw/", Handler: mount}}}),
					ws.New(ws.Config{}),
				},
				Clock: func() time.Time { return frozen },
			},
			Configure: func(cfg *Config, _ *Env) { Section[taggedConfig](cfg).Tag = "v1" },
		})
		if err != nil {
			t.Fatal(err)
		}
		h, err := web.Handler(a)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/raw/x", "/ws"} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			want := []string{"module"}
			if len(own) > 0 {
				want = []string{"app", "module"}
			}
			if got := rec.Header().Values("X-Order"); !slices.Equal(got, want) {
				t.Errorf("%s: middleware order = %v, want %v", path, got, want)
			}
		}
		want := []string{"mount"}
		if len(own) > 0 {
			want = []string{"middleware /raw/x", "mount", "middleware /ws"}
		}
		if !slices.Equal(seen, want) {
			t.Errorf("seen = %v, want %v", seen, want)
		}
	}
	if _, err := taggedModule.From(context.Background()); err == nil {
		t.Error("From(context.Background()) succeeded")
	}
}

// A middleware of a module does nothing in an app without an HTTP channel, and a
// mounted handler works without any middleware.
func TestMountReachesTheAppWithoutMiddleware(t *testing.T) {
	a, err := New(Options[core.App]{
		Env: NewEnv(nil),
		Config: Config{Channels: []core.Channel{web.New(web.Config{Mounts: []web.Mount{{Path: "/raw", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := taggedModule.From(r.Context()); err != nil {
				t.Error(err)
			}
			_, _ = io.WriteString(w, "ok")
		})}}})}},
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := web.Handler(a)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/raw", nil))
	if rec.Body.String() != "ok" {
		t.Errorf("GET /raw = %d %s", rec.Code, rec.Body)
	}
	if _, err := New(Options[core.App]{Env: NewEnv(nil), Configure: func(cfg *Config, _ *Env) { Section[taggedConfig](cfg).Tag = "v1" }}); err != nil {
		t.Error(err)
	}
}

func TestHTTPReplacesCallingApp(t *testing.T) {
	frozen := time.Unix(42, 0)
	var seen int
	check := func(ctx context.Context) {
		seen++
		tag, err := taggedModule.From(ctx)
		if err != nil || tag != "receiver" || !core.Now(ctx).Equal(frozen) || core.Current(ctx).Command != nil {
			t.Errorf("wrong request context: tag=%q err=%v clock=%v command=%v", tag, err, core.Now(ctx), core.Current(ctx).Command)
		}
	}
	cfg := &web.Config{Middleware: []func(http.Handler) http.Handler{
		func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { check(r.Context()); next.ServeHTTP(w, r) })
		},
	}, Mounts: []web.Mount{{Path: "/check", Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { check(r.Context()) })}}}
	receiver, err := New(Options[core.App]{Env: NewEnv(nil), Config: Config{Channels: []core.Channel{web.New(*cfg)}, Clock: func() time.Time { return frozen }}, Configure: func(c *Config, _ *Env) { Section[taggedConfig](c).Tag = "receiver" }})
	if err != nil {
		t.Fatal(err)
	}
	h, err := web.Handler(receiver)
	if err != nil {
		t.Fatal(err)
	}
	var cmd *core.Command[core.NoInput, core.NoOutput]
	_, err = New(Options[core.App]{Env: NewEnv(nil), Register: func(a *core.App) {
		cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "GET", "/check", nil))
			return core.NoOutput{}, nil
		})
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil || seen != 2 {
		t.Fatalf("Call: %v, checks=%d", err, seen)
	}
}

type mountedConfig struct{ Path string }

type rivalConfig struct{ Path string }

// Two modules that mount a handler on the apps that set their Path.
var (
	_ = Register(mountsOf("mountone", func(c mountedConfig) string { return c.Path }))
	_ = Register(mountsOf("mounttwo", func(c rivalConfig) string { return c.Path }))
)

func mountsOf[C any](name string, path func(C) string) Module[C, string] {
	return Module[C, string]{
		Name:  name,
		Start: func(c C) (string, error) { return path(c), nil },
		Mounts: func(path string) []web.Mount {
			if path == "" {
				return nil
			}
			return []web.Mount{{Path: path, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, err := taggedModule.From(r.Context()); err != nil {
					w.WriteHeader(http.StatusInternalServerError)
				}
				_, _ = io.WriteString(w, name)
			})}}
		},
	}
}

func TestModuleMounts(t *testing.T) {
	text := func(s string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, s) })
	}
	build := func(app *web.Config, one, two string, routes func(*core.App)) (*core.App, error) {
		var channels []core.Channel
		if app != nil {
			channels = append(channels, web.New(*app))
		}
		return New(Options[core.App]{
			Env: NewEnv(nil), Channels: channels, Register: routes,
			Configure: func(cfg *Config, _ *Env) {
				Section[mountedConfig](cfg).Path = one
				Section[rivalConfig](cfg).Path = two
			},
		})
	}
	routes := func(a *core.App) {
		a.HTTP("GET /files/taken").Handler(text("route"))
		a.HTTP("GET /files/{id}/raw").Handler(text("param"))
	}
	route := func(pattern string) func(*core.App) {
		return func(a *core.App) { a.HTTP(pattern).Handler(text("route")) }
	}
	for _, tc := range []struct {
		name   string
		own    []web.Mount
		routes func(*core.App)
		want   map[string]string
	}{
		{"module", []web.Mount{{Path: "/files/own/a/", Handler: text("own")}}, routes, map[string]string{
			"GET /files/a": "mountone", "GET /files/taken": "route", "PUT /files/taken": "mountone", "GET /files/7/raw": "param", "GET /files/own/a/b": "own", "GET /two/a": "mounttwo",
		}},
		{"app mount wins", []web.Mount{{Path: "/files/", Handler: text("own")}}, nil, map[string]string{"GET /files/a": "own", "GET /two/a": "mounttwo"}},
		{"app wildcard mount wins", []web.Mount{{Path: "/files/{path...}", Handler: text("own")}}, nil, map[string]string{"GET /files/a": "own"}},
		{"app route on the path wins", nil, route("GET /files/{name...}"), map[string]string{"GET /files/a": "route", "GET /files/": "route", "PUT /files/a": "mountone"}},
		{"app route on the root of the path", nil, route("GET /files/"), map[string]string{"GET /files/": "route", "GET /files/a": "mountone"}},
		{"app catch-all route", nil, route("GET /{path...}"), map[string]string{"GET /files/a": "mountone", "GET /files/a/b": "mountone", "PUT /files/a": "mountone", "GET /": "route", "GET /a/b": "route"}},
		{"app catch-all mount", []web.Mount{{Path: "/", Handler: text("own")}}, nil, map[string]string{"GET /files/a": "mountone", "POST /": "own"}},
		{"app catch-all under a parameter", nil, route("GET /{lang}/{path...}"), map[string]string{"GET /files/a": "mountone", "GET /en/a": "route"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Spare capacity: an append in place would write into the caller's slice.
			own := append(make([]web.Mount, 0, 8), tc.own...)
			a, err := build(&web.Config{Mounts: own}, "/files/", "/two/", tc.routes)
			if err != nil {
				t.Fatal(err)
			}
			if spare := own[:cap(own)][len(own)]; spare.Path != "" {
				t.Errorf("the caller's Mounts got %q", spare.Path)
			}
			h, err := web.Handler(a)
			if err != nil {
				t.Fatal(err)
			}
			for target, want := range tc.want {
				method, path, _ := strings.Cut(target, " ")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
				if rec.Code != http.StatusOK || rec.Body.String() != want {
					t.Errorf("%s = %d %q, want %q", target, rec.Code, rec.Body, want)
				}
			}
		})
	}
	for _, pattern := range []string{"GET /{a}/{b}", "GET /{lang}/b/{path...}", "POST /{a}/files/{b}", "GET /{a}/"} {
		_, err := build(&web.Config{}, "/files/", "", route(pattern))
		_, path, _ := strings.Cut(pattern, " ")
		if err == nil || !strings.Contains(err.Error(), "mountone module: /files/ and "+path+", at ") || !strings.Contains(err.Error(), "module_http_test.go:") {
			t.Errorf("%s beside a module: %v", pattern, err)
		}
	}
	if _, err := build(nil, "/files/", "/files/", nil); err != nil {
		t.Errorf("without an HTTP channel: %v", err)
	}
	_, err := build(&web.Config{}, "/files/", "/files/", nil)
	if err == nil || !strings.Contains(err.Error(), "mountone module") || !strings.Contains(err.Error(), "mounttwo module") {
		t.Errorf("two modules on one path: %v", err)
	}
}

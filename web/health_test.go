package web_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/web"
)

func healthHandler(t *testing.T, cfg web.Config, routes func(*core.App)) (http.Handler, *core.App) {
	t.Helper()
	app := boot.New(core.App{}, web.New(cfg))
	if routes != nil {
		routes(app)
	}
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	return h, app
}

func status(h http.Handler, method, path string) int {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec.Code
}

func healthRoute(context.Context, core.NoInput) (string, core.NoErrors) { return "route", nil }

func TestHealthRunsBeforeEverything(t *testing.T) {
	refuse := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	}
	h, app := healthHandler(t, web.Config{
		Health: "/up", Middleware: []func(http.Handler) http.Handler{refuse}, CrossOrigin: http.NewCrossOriginProtection(),
		CORS: web.CORSConfig{Paths: []string{"*"}},
	}, func(a *core.App) { a.HTTP("GET /name").Command(healthRoute) })
	if got := status(h, http.MethodGet, "/name"); got != http.StatusTeapot {
		t.Fatalf("GET /name = %d, want the middleware's %d", got, http.StatusTeapot)
	}

	srv := httptest.NewServer(h)
	defer srv.Close()
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+"/up?probe=1", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "10.0.0.7" // a platform checks by address
		req.Header.Set("Origin", "https://other.example.com")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if err != nil || res.StatusCode != http.StatusOK || strings.Contains(string(body), "Application up") != (method == http.MethodGet) {
			t.Errorf("%s /up = %d %q, %v", method, res.StatusCode, body, err)
		}
		if v := res.Header.Get("Vary") + res.Header.Get("Access-Control-Allow-Origin"); v != "" {
			t.Errorf("%s /up passed CORS: %q", method, v)
		}
	}
	for _, r := range [][2]string{{http.MethodPost, "/up"}, {http.MethodGet, "/up/"}, {http.MethodGet, "/upper"}} {
		if got := status(h, r[0], r[1]); got != http.StatusTeapot {
			t.Errorf("%s %s = %d: the health check answered it", r[0], r[1], got)
		}
	}

	spec, err := web.Spec(app)
	if err != nil || strings.Contains(string(spec), `"/up"`) {
		t.Errorf("the health route is in the OpenAPI document: %v\n%s", err, spec)
	}
}

func TestHealthPath(t *testing.T) {
	for _, tc := range []struct {
		health, path string
		want         int
	}{
		{"", "/up", http.StatusNotFound},
		{"-", "/up", http.StatusNotFound},
		{"up/", "/up", http.StatusOK},
		{"/internal/health", "/internal/health", http.StatusOK},
		{"/", "/", http.StatusOK},
	} {
		h, _ := healthHandler(t, web.Config{Health: tc.health}, nil)
		if got := status(h, http.MethodGet, tc.path); got != tc.want {
			t.Errorf("Health %q: GET %s = %d, want %d", tc.health, tc.path, got, tc.want)
		}
	}
	for _, health := range []string{"/{id}", "GET /up", "/up?x=1", "/a//b", "/../up", "/%75p", "http://localhost/up"} {
		if _, err := web.Handler(boot.New(core.App{}, web.New(web.Config{Health: health}))); err == nil || !strings.Contains(err.Error(), "must be a plain path such as /up") {
			t.Errorf("Health %q: %v", health, err)
		}
	}
}

func TestHealthClashes(t *testing.T) {
	route := func(pattern string) func(*core.App) {
		return func(a *core.App) { a.HTTP(pattern).Command(healthRoute) }
	}
	for name, tc := range map[string]struct {
		cfg    web.Config
		routes func(*core.App)
		want   string
	}{
		"a command":    {routes: route("GET /up"), want: `web: Health "/up" is already used at health_test.go:`},
		"HEAD":         {routes: route("HEAD /up"), want: `web: Health "/up" is already used at health_test.go:`},
		"a handler":    {routes: func(a *core.App) { a.HTTP("GET /up").Handler(http.NotFoundHandler()) }, want: `web: Health "/up" is already used at health_test.go:`},
		"a mount":      {cfg: web.Config{Mounts: []web.Mount{{Path: "/up", Handler: http.NotFoundHandler()}}}, want: `"/up" is already used at web: Health`},
		"the document": {cfg: web.Config{OpenAPIPath: "/up"}, want: `"/up" is already used at web: Health`},
	} {
		t.Run(name, func(t *testing.T) {
			tc.cfg.Health = "/up"
			app := boot.New(core.App{}, web.New(tc.cfg))
			if tc.routes != nil {
				tc.routes(app)
			}
			if err := app.Build(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Build = %v, want %q", err, tc.want)
			}
		})
	}

	// It hides no other method, nor a pattern that also matches other paths.
	h, _ := healthHandler(t, web.Config{Health: "/up", OpenAPIPath: "-"}, func(a *core.App) {
		a.HTTP("POST /up").Command(healthRoute)
		a.HTTP("HEAD /{page}").Handler(http.NotFoundHandler())
	})
	if get, post := status(h, http.MethodGet, "/up"), status(h, http.MethodPost, "/up"); get != http.StatusOK || post != http.StatusCreated && post != http.StatusOK {
		t.Errorf("GET /up = %d, POST /up = %d", get, post)
	}
}

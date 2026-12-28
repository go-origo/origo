package web_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/observe"
	"github.com/go-origo/origo/internal/observetest"
	"github.com/go-origo/origo/web"
)

type orderInput struct {
	ID int `json:"id"`
}

func showOrder(context.Context, orderInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func failOrder(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, errors.New("boom")
}

func newObserved(t *testing.T, cfg web.Config) (http.Handler, *observetest.Recorder) {
	t.Helper()
	rec := &observetest.Recorder{}
	app := boot.NewWith(core.App{}, map[any]any{observe.Key{}: []observe.Observer{rec}}, nil, nil, web.New(cfg))
	app.HTTP("GET /orders/{id}").Command(showOrder)
	app.HTTP("POST /orders").Command(failOrder)
	app.HTTP("GET /dir/").Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	return h, rec
}

func TestObserveRequests(t *testing.T) {
	mount := func(path string, f http.HandlerFunc) web.Mount { return web.Mount{Path: path, Handler: f} }
	h, rec := newObserved(t, web.Config{
		CrossOrigin: http.NewCrossOriginProtection(),
		Mounts: []web.Mount{
			mount("/files/{owner}/", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "x") }),
			mount("/flush", func(w http.ResponseWriter, _ *http.Request) { w.(http.Flusher).Flush() }),
			{Path: "/storage/", Handler: channel.ModuleHandler{Module: "drive", Handler: http.NotFoundHandler()}},
			mount("/early", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusEarlyHints)
				w.WriteHeader(http.StatusAccepted)
			}),
		},
		Middleware: []func(http.Handler) http.Handler{func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Has("teapot") {
					w.WriteHeader(http.StatusTeapot)
					return
				}
				next.ServeHTTP(w, r)
			})
		}},
	})
	for _, tc := range []struct {
		method, target string
		want           string // the last line
	}{
		{"GET", "/orders/7?token=secret", "GET /orders/{id} status=204"},
		{"HEAD", "/orders/7", "HEAD /orders/{id} status=204"},
		{"GET", "/orders/7?teapot", "GET /orders/{id} status=418"},
		{"POST", "/orders", "POST /orders status=500"},
		{"GET", "/dir/", "GET /dir/ status=200"},
		{"GET", "/openapi.json", "GET /openapi.json status=200"},
		{"GET", "/files/secret/a", "GET /files/{owner}/ status=200"},
		{"GET", "/flush", "GET /flush status=200"},
		{"GET", "/early", "GET /early status=202"},
		{"GET", "/storage/secret.png?sig=secret", "GET /storage/ status=404"},
		// Without a route, no name comes from the client.
		{"GET", "/secret", "GET status=404"},
		{"DELETE", "/orders/7", "DELETE status=405"},
		{"GET", "/files/secret", "GET status=307"},
		{"GET", "/files/x/../secret/", "GET status=307"},
		{"CONNECT", "/files/secret", "HTTP status=307"},
		{"SECRET", "/secret", "HTTP status=404"},
	} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(tc.method, tc.target, nil))
		lines := rec.Take()
		if got := lines[len(lines)-1]; got != "< request "+tc.want {
			t.Errorf("%s %s: got %q, want %q", tc.method, tc.target, got, tc.want)
		}
		if all := strings.Join(lines, "\n"); strings.Contains(all, "secret") || strings.Contains(all, "SECRET") {
			t.Errorf("%s %s: input leaked into %s", tc.method, tc.target, all)
		}
	}

	// CrossOrigin refuses the request before the middleware runs.
	r := httptest.NewRequest(http.MethodPost, "/orders", nil)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	h.ServeHTTP(httptest.NewRecorder(), r)
	if got := strings.Join(rec.Take(), "\n"); got != "> request POST /orders\n< request POST /orders status=403" {
		t.Errorf("got:\n%s", got)
	}
}

// A middleware can rewrite the path, so the route is known only after it.
func TestObserveNamesTheRouteThatRan(t *testing.T) {
	h, rec := newObserved(t, web.Config{Middleware: []func(http.Handler) http.Handler{
		func(next http.Handler) http.Handler { return http.StripPrefix("/api", next) },
	}})
	for target, want := range map[string]string{
		"/api/orders/7": "> request GET\n  > command web_test.showOrder\n  < command web_test.showOrder channel=http\n< request GET /orders/{id} status=204",
		"/api/secret":   "> request GET\n< request GET status=404",
		"/orders/7":     "> request GET /orders/{id}\n< request GET /orders/{id} status=404", // the middleware answers
	} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, target, nil))
		if got := strings.Join(rec.Take(), "\n"); got != want {
			t.Errorf("%s: got:\n%s\nwant:\n%s", target, got, want)
		}
	}
}

// http.TimeoutHandler answers while the handler still runs, so the race detector
// checks the name here.
func TestObserveTimeoutHandler(t *testing.T) {
	h, rec := newObserved(t, web.Config{Middleware: []func(http.Handler) http.Handler{
		func(next http.Handler) http.Handler { return http.TimeoutHandler(next, time.Nanosecond, "") },
	}})
	for range 20 {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/dir/", nil))
	}
	if n := strings.Count(strings.Join(rec.Take(), "\n"), "< request GET /dir/ status="); n != 20 {
		t.Errorf("%d requests ended, want 20", n)
	}
}

// The command runs with the context of the request's observer, and its original
// error reaches the observer while the client gets a generic one.
func TestObserveNestsCommandsInRequests(t *testing.T) {
	h, rec := newObserved(t, web.Config{})
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/orders", nil))
	want := `> request POST /orders
  > command web_test.failOrder
  < command web_test.failOrder channel=http error="boom"
< request POST /orders status=500`
	if got := strings.Join(rec.Take(), "\n"); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestObserveHijackAndPanic(t *testing.T) {
	h, rec := newObserved(t, web.Config{Mounts: []web.Mount{
		{Path: "/hijack", Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
		})},
		{Path: "/panic", Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })},
	}})
	srv := httptest.NewServer(h)
	defer srv.Close()
	for path, want := range map[string]string{
		"/hijack": "< request GET /hijack status=101",
		"/panic":  `< request GET /panic error="web: the handler panicked or aborted"`,
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := srv.Client().Do(req); err == nil {
			_ = resp.Body.Close()
			t.Errorf("%s answered %d", path, resp.StatusCode)
		}
		// The client can see the end of the connection first.
		got := rec.Take()
		for deadline := time.Now().Add(5 * time.Second); len(got) < 2 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			got = append(got, rec.Take()...)
		}
		if len(got) != 2 || got[1] != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
}

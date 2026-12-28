package web_test

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/web/middleware"
)

const spa = "https://spa.test"

type (
	corsIn struct {
		Fail string `json:"fail" http:"query=fail" validate:"max=20"`
	}
	corsUnauthorized struct {
		core.Unauthenticated[corsUnauthorized]
	}
	corsForbidden struct {
		core.Forbidden[corsForbidden]
	}
	corsLimited struct {
		core.Limited[corsLimited]
	}
)

func corsApp(t testing.TB, cfg web.Config) http.Handler {
	t.Helper()
	app := boot.New(core.App{}, web.New(cfg))
	users := func(_ context.Context, in corsIn) (string, core.Err3[corsUnauthorized, corsForbidden, corsLimited]) {
		switch in.Fail {
		case "401":
			return "", corsUnauthorized{}
		case "403":
			return "", corsForbidden{}
		case "429":
			return "", corsLimited{}
		case "500":
			return "", errors.New("broken")
		case "panic":
			panic("broken")
		}
		return "users", nil
	}
	app.HTTP("GET /api/users").Command(users)
	app.HTTP("GET /api").Command(users)
	app.HTTP("GET /apiary").Command(users)
	app.HTTP("GET /dashboard").Command(users)
	app.HTTP("GET /{page}").Command(func(context.Context, struct {
		Page string `json:"page"`
	}) (string, core.NoErrors) {
		return "page", nil
	})
	app.HTTP("DELETE /api/users/{id}").Command(func(context.Context, struct {
		ID int `json:"id"`
	}) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	})
	app.HTTP("GET /api/count").Stream(func(_ context.Context, in corsIn, s *core.Stream[streamItem]) core.Err[corsForbidden] {
		if in.Fail != "" {
			return corsForbidden{}
		}
		return core.NoErrors(s.Send(streamItem{1}))
	})
	app.HTTP("GET /api/own").Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Vary", "Accept")
		w.Header().Set("Access-Control-Allow-Origin", "https://own.test")
	}))
	app.HTTP("GET /api/set").Command(func(ctx context.Context, _ core.NoInput) (string, core.NoErrors) {
		core.SetResponseHeader(ctx, "Access-Control-Allow-Origin", "https://own.test")
		return "set", nil
	})
	app.HTTP("OPTIONS /api/options").Command(func(context.Context, core.NoInput) (string, core.NoErrors) { return "mine", nil })
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func corsRequest(h http.Handler, method, target string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, nil)
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func preflight(h http.Handler, origin, method, target, headers string) http.Header {
	rec := corsRequest(h, http.MethodOptions, target, "Origin", origin, "Access-Control-Request-Method", method, "Access-Control-Request-Headers", headers)
	rec.Header().Set("Status", http.StatusText(rec.Code))
	return rec.Header()
}

func wantHeader(t *testing.T, h http.Header, name string, want ...string) {
	t.Helper()
	if got := h.Values(name); !slices.Equal(got, want) {
		t.Errorf("%s = %q, want %q", name, got, want)
	}
}

func TestCORSDefaultPaths(t *testing.T) {
	h := corsApp(t, web.Config{})
	for path, open := range map[string]bool{
		"/api/users": true, "/api/users/": true, "/%61pi/users": true, "/api/missing": true, "/api/a%2Fb": true, "/api/100%25": true,
		"/api/%2F%2F": true, "//api/%2Fa": true,
		"/api": false, "/api/": false, "/apiary": false, "/dashboard": false, "/v1/api/users": false, "/openapi.json": false,
		// One segment, which routing gives to GET /{page}.
		"/api%2Fusers": false, "/api%2fusers": false, "/api%252Fusers": false, "/api%2F/": false,
	} {
		rec := corsRequest(h, http.MethodGet, path, "Origin", spa)
		if got := rec.Header().Get("Access-Control-Allow-Origin") == "*"; got != open {
			t.Errorf("GET %s: allowed = %v, want %v (%v)", path, got, open, rec.Header())
		}
		if got := rec.Header().Get("Vary") == "Origin"; got != open {
			t.Errorf("GET %s: Vary = %q", path, rec.Header().Values("Vary"))
		}
	}
	// A cache must tell a response to no origin from the others.
	rec := corsRequest(h, http.MethodGet, "/api/users")
	wantHeader(t, rec.Header(), "Vary", "Origin")
	wantHeader(t, rec.Header(), "Access-Control-Allow-Origin")
	wantHeader(t, corsRequest(h, http.MethodGet, "/api/users", "Origin", spa).Header(), "Access-Control-Allow-Credentials")
}

func TestCORSPreflight(t *testing.T) {
	h := corsApp(t, web.Config{CORS: web.CORSConfig{MaxAge: time.Hour}})
	got := preflight(h, spa, http.MethodDelete, "/api/users/7", "content-type,x-xsrf-token")
	wantHeader(t, got, "Status", "No Content")
	wantHeader(t, got, "Access-Control-Allow-Origin", "*")
	wantHeader(t, got, "Access-Control-Allow-Methods", "DELETE")
	wantHeader(t, got, "Access-Control-Allow-Headers", "content-type,x-xsrf-token")
	wantHeader(t, got, "Access-Control-Max-Age", "3600")
	wantHeader(t, got, "Access-Control-Allow-Credentials")
	wantHeader(t, got, "Vary", "Origin, Access-Control-Request-Method, Access-Control-Request-Headers")

	got = preflight(h, spa, http.MethodPost, "/dashboard", "")
	wantHeader(t, got, "Status", "Method Not Allowed")
	wantHeader(t, got, "Access-Control-Allow-Origin")

	// Another OPTIONS request reaches its route.
	if rec := corsRequest(h, http.MethodOptions, "/api/options", "Origin", spa); !strings.Contains(rec.Body.String(), "mine") || rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("OPTIONS /api/options = %d %s %v", rec.Code, rec.Body, rec.Header())
	}
}

func TestCORSOnEveryResponse(t *testing.T) {
	protection := http.NewCrossOriginProtection()
	h := corsApp(t, web.Config{
		CORS:        web.CORSConfig{AllowedOrigins: []string{spa}, AllowCredentials: true, ExposedHeaders: []string{"x-total", "ETag"}},
		CrossOrigin: protection,
		Middleware:  []func(http.Handler) http.Handler{middleware.Recoverer()},
		Mounts: []web.Mount{{Path: "/api/files/", Handler: http.StripPrefix("/api/files/", http.FileServerFS(fstest.MapFS{
			"a.txt": {Data: []byte("file")},
		}))}},
	})
	for _, c := range []struct {
		method, target string
		status         int
	}{
		{"GET", "/api/users", 200},
		{"HEAD", "/api/users", 200},
		{"GET", "/api/users?fail=" + strings.Repeat("x", 21), 400},
		{"GET", "/api/users?fail=401", 401},
		{"GET", "/api/users?fail=403", 403},
		{"DELETE", "/api/users/7", 403}, // CrossOrigin refuses it
		{"GET", "/api/missing", 404},
		{"GET", "/api/users/7", 405},
		{"GET", "/api/users?fail=429", 429},
		{"GET", "/api/users?fail=500", 500},
		{"GET", "/api/users?fail=panic", 500},
		{"GET", "/api/count", 200},
		{"GET", "/api/count?fail=1", 403},
		{"GET", "/api/files/a.txt", 200},
		{"GET", "/api/files/missing", 404},
	} {
		t.Run(c.method+" "+c.target, func(t *testing.T) {
			rec := corsRequest(h, c.method, c.target, "Origin", spa, "Sec-Fetch-Site", "cross-site")
			if rec.Code != c.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, c.status, rec.Body)
			}
			got := rec.Result().Header // as sent, not as changed later
			wantHeader(t, got, "Access-Control-Allow-Origin", spa)
			wantHeader(t, got, "Access-Control-Allow-Credentials", "true")
			wantHeader(t, got, "Access-Control-Expose-Headers", "X-Total, Etag")
			wantHeader(t, got, "Vary", "Origin")

			rec = corsRequest(h, c.method, c.target, "Origin", "https://evil.test", "Sec-Fetch-Site", "cross-site")
			wantHeader(t, rec.Header(), "Access-Control-Allow-Origin")
			wantHeader(t, rec.Header(), "Access-Control-Allow-Credentials")
			wantHeader(t, rec.Header(), "Vary", "Origin")
		})
	}
}

func TestCORSHandlerHeadersWin(t *testing.T) {
	h := corsApp(t, web.Config{})
	rec := corsRequest(h, http.MethodGet, "/api/own", "Origin", spa)
	wantHeader(t, rec.Header(), "Access-Control-Allow-Origin", "https://own.test")
	wantHeader(t, rec.Header(), "Vary", "Origin", "Accept")
	wantHeader(t, corsRequest(h, http.MethodGet, "/api/set", "Origin", spa).Header(), "Access-Control-Allow-Origin", "https://own.test")

	// Add, unlike Set, would send two values if the default were already there.
	h = corsApp(t, web.Config{Middleware: []func(http.Handler) http.Handler{func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Add("Access-Control-Allow-Origin", "https://mw.test")
			next.ServeHTTP(w, r)
		})
	}}})
	wantHeader(t, corsRequest(h, http.MethodGet, "/api/users", "Origin", spa).Header(), "Access-Control-Allow-Origin", "https://mw.test")
	// The shared values are never appended to.
	wantHeader(t, corsRequest(corsApp(t, web.Config{}), http.MethodGet, "/api/users", "Origin", spa).Header(), "Access-Control-Allow-Origin", "*")
}

func TestCORSSettings(t *testing.T) {
	h := corsApp(t, web.Config{CORS: web.CORSConfig{
		Paths:                 []string{"/dashboard", "api/*/x", "p%2Fq"},
		AllowedOrigins:        []string{"https://App.example.com", "https://*.example.org", "http://localhost:*"},
		AllowedOriginPatterns: []*regexp.Regexp{regexp.MustCompile(`^https://pr-\d+\.example\.net$`)},
		AllowedMethods:        []string{"GET"},
		AllowedHeaders:        []string{"Content-Type", "X-Key"},
	}})
	for origin, allowed := range map[string]bool{
		"https://app.example.com": true, "https://a.b.example.org": true, "http://localhost:5173": true, "https://pr-42.example.net": true,
		"https://example.org": false, "http://app.example.com": false, "https://app.example.com:8443": false,
		"https://app.example.com.evil.test": false, "https://pr-x.example.net": false, "https://pr-1.example.net.evil.test": false, "null": false,
	} {
		var want []string
		if allowed {
			want = []string{origin}
		}
		wantHeader(t, corsRequest(h, http.MethodGet, "/dashboard", "Origin", origin).Header(), "Access-Control-Allow-Origin", want...)
		wantHeader(t, preflight(h, origin, "GET", "/dashboard", "content-type,x-key"), "Access-Control-Allow-Origin", want...)
	}
	const app = "https://app.example.com"
	for _, refused := range []http.Header{
		preflight(h, app, "DELETE", "/dashboard", ""), preflight(h, app, "GET", "/dashboard", "content-type,x-secret"),
		preflight(h, app, "GET", "/api/users", ""), corsRequest(h, http.MethodPost, "/dashboard", "Origin", app).Header(),
	} {
		wantHeader(t, refused, "Access-Control-Allow-Origin")
	}
	wantHeader(t, corsRequest(h, http.MethodOptions, "/dashboard", "Origin", app).Header(), "Access-Control-Allow-Origin", app)
	for path, open := range map[string]bool{"/api/a/b/x": true, "/api/x": false, "/api/users": false, "/p%2Fq": true, "/p/q": false} {
		if got := corsRequest(h, http.MethodGet, path, "Origin", app).Header().Get("Access-Control-Allow-Origin") != ""; got != open {
			t.Errorf("GET %s: allowed = %v, want %v", path, got, open)
		}
	}

	// Credentials name the origin, also when every origin is allowed.
	h = corsApp(t, web.Config{CORS: web.CORSConfig{AllowCredentials: true}})
	for _, got := range []http.Header{corsRequest(h, http.MethodGet, "/api/users", "Origin", spa).Header(), preflight(h, spa, "PUT", "/api/users", "")} {
		wantHeader(t, got, "Access-Control-Allow-Origin", spa)
		wantHeader(t, got, "Access-Control-Allow-Credentials", "true")
	}
}

func TestDisableCORS(t *testing.T) {
	h := corsApp(t, web.Config{DisableCORS: true})
	got := corsRequest(h, http.MethodGet, "/api/users", "Origin", spa).Header()
	wantHeader(t, got, "Access-Control-Allow-Origin")
	wantHeader(t, got, "Vary")
	wantHeader(t, preflight(h, spa, http.MethodPost, "/api/users", ""), "Status", "Method Not Allowed")
}

func TestCORSConfigErrors(t *testing.T) {
	origins := func(o ...string) web.CORSConfig { return web.CORSConfig{AllowedOrigins: o} }
	for want, c := range map[string]web.CORSConfig{
		`CORS.Paths[1] ""`:                                 {Paths: []string{"api/*", ""}},
		`CORS.Paths[0] "GET /api/*"`:                       {Paths: []string{"GET /api/*"}},
		`CORS.Paths[0] "/api/{id}"`:                        {Paths: []string{"/api/{id}"}},
		`CORS.AllowedOrigins[0] ""`:                        origins(""),
		`"app.example.com" must be an origin`:              origins("app.example.com"),
		`"https://*.*.com" may have only one *`:            origins("https://*.*.com"),
		`"https://a.com/" must end at the host`:            origins("https://a.com/"),
		`"https://*.a.com/x" must end at the host`:         origins("https://*.a.com/x"),
		`"https://a.com,https://b.com" must be a single`:   origins("https://a.com,https://b.com"),
		`"https://münchen.de" must be plain ASCII`:         origins("https://münchen.de"),
		`"https://a.com:443" must leave out the default`:   origins("https://a.com:443"),
		`"HTTPS://a.com:443" must leave out the default`:   origins("HTTPS://a.com:443"),
		`"https://a.com:" must end with a port`:            origins("https://a.com:"),
		`"https://a.com:99999" must end with a port`:       origins("https://a.com:99999"),
		`"https://a.com:080" must end with a port`:         origins("https://a.com:080"),
		`"https://a.com:0" must end with a port`:           origins("https://a.com:0"),
		`"https://a.com:x" must be an origin`:              origins("https://a.com:x"),
		`"https://[::1" must be an origin`:                 origins("https://[::1"),
		`"://a.com" must be an origin`:                     origins("://a.com"),
		`CORS.Paths[0] "https://x.com/api/*"`:              {Paths: []string{"https://x.com/api/*"}},
		`"p%2fq" may only have the escapes %2F`:            {Paths: []string{"p%2fq"}},
		`"caf%C3%A9" may only have the escapes %2F`:        {Paths: []string{"caf%C3%A9"}},
		`"%61pi/*" may only have the escapes %2F`:          {Paths: []string{"%61pi/*"}},
		"CORS.AllowedOriginPatterns[0] is nil":             {AllowedOriginPatterns: []*regexp.Regexp{nil}},
		`CORS.AllowedMethods[0] "get"`:                     {AllowedMethods: []string{"get"}},
		`CORS.AllowedMethods[0] "*"`:                       {AllowedMethods: []string{"*"}},
		`CORS.AllowedHeaders[0] "X-A, X-B"`:                {AllowedHeaders: []string{"X-A, X-B"}},
		`CORS.ExposedHeaders[0] ""`:                        {ExposedHeaders: []string{""}},
		"CORS.ExposedHeaders[0]: a browser takes *":        {ExposedHeaders: []string{"*"}, AllowCredentials: true},
		"CORS.MaxAge must be nonnegative":                  {MaxAge: -time.Second},
		"CORS.MaxAge must be at least a second, got 500ms": {MaxAge: 500 * time.Millisecond},
	} {
		err := boot.New(core.App{}, web.New(web.Config{CORS: c, ReadHeaderTimeout: -1})).Build()
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "ReadHeaderTimeout") {
			t.Errorf("Build() = %v, want %q and the timeout", err, want)
		}
	}
	for _, c := range []web.CORSConfig{
		origins("*"), origins("null", "*.example.com", "https://*", "http://localhost:*", "capacitor://localhost", "http://[::1]:5173", "HTTPS://a.com:8443", "https://a.com:80", "https://*.a.com:8443"),
		{Paths: []string{"café/*", "p%2Fq", "100%25"}},
		{Paths: []string{"*"}, AllowedHeaders: []string{"*"}, ExposedHeaders: []string{"*"}, AllowedMethods: []string{"PURGE"}},
	} {
		if err := boot.New(core.App{}, web.New(web.Config{CORS: c})).Build(); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

// Outside the paths, and for a WebSocket, the next handler gets the server's own writer.
func TestCORSLeavesOtherRequestsAlone(t *testing.T) {
	var got http.ResponseWriter
	h := corsApp(t, web.Config{Middleware: []func(http.Handler) http.Handler{func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { got = w })
	}}})
	for path, headers := range map[string][]string{
		"/dashboard": {"Origin", spa},
		"/api/ws":    {"Origin", spa, "Connection", "Upgrade", "Upgrade", "WebSocket"},
	} {
		if rec := corsRequest(h, http.MethodGet, path, headers...); got != rec || len(rec.Header()) > 0 {
			t.Errorf("GET %s: writer %T, headers %v", path, got, rec.Header())
		}
	}

	// Not a handshake, so a cache may keep the response.
	for _, headers := range [][]string{{"Upgrade", "websocket"}, {"Upgrade", "h2c", "Connection", "Upgrade"}} {
		rec := corsRequest(corsApp(t, web.Config{}), http.MethodGet, "/api/users", append(headers, "Origin", spa)...)
		wantHeader(t, rec.Header(), "Access-Control-Allow-Origin", "*")
		wantHeader(t, rec.Header(), "Vary", "Origin")
	}

	r := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	r.Header.Set("Origin", spa)
	encoded := httptest.NewRequest(http.MethodGet, "/a%2Fb", nil)
	w := &discardWriter{header: http.Header{}}
	allocs := func(cfg web.Config) float64 {
		cfg.Middleware = []func(http.Handler) http.Handler{func(http.Handler) http.Handler {
			return http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
		}}
		h := corsApp(t, cfg)
		return testing.AllocsPerRun(100, func() { h.ServeHTTP(w, r); h.ServeHTTP(w, encoded) })
	}
	if on, off := allocs(web.Config{}), allocs(web.Config{DisableCORS: true}); on > off {
		t.Errorf("a request outside the paths allocates %v times, %v without CORS", on, off)
	}
}

// On a real server the writer keeps what handlers use, and the headers come first
// whichever method starts the response.
func TestCORSResponseWriter(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"nothing": func(http.ResponseWriter, *http.Request) {},
		"flusher": func(w http.ResponseWriter, _ *http.Request) { w.(http.Flusher).Flush() },
		"controller": func(w http.ResponseWriter, _ *http.Request) {
			rc := http.NewResponseController(w)
			if err := errors.Join(rc.SetWriteDeadline(time.Now().Add(time.Minute)), rc.EnableFullDuplex(), rc.Flush()); err != nil {
				t.Error(err)
			}
		},
		"early hints": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Set("Vary", "Accept")
			w.WriteHeader(http.StatusOK)
		},
		"copy": func(w http.ResponseWriter, _ *http.Request) {
			if _, ok := w.(io.ReaderFrom); !ok {
				t.Error("no io.ReaderFrom")
			}
			_, _ = io.Copy(w, struct{ io.Reader }{strings.NewReader("copied")})
		},
		"hijack": func(w http.ResponseWriter, _ *http.Request) {
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 0\r\nAccess-Control-Allow-Origin: *\r\nVary: Origin\r\n\r\n")
			_ = rw.Flush()
			_ = conn.Close()
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(corsApp(t, web.Config{Mounts: []web.Mount{{Path: "/api/raw", Handler: handler}}}))
			defer srv.Close()
			r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api/raw", nil)
			if err != nil {
				t.Fatal(err)
			}
			r.Header.Set("Origin", spa)
			res, err := srv.Client().Do(r)
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			wantHeader(t, res.Header, "Access-Control-Allow-Origin", "*")
			if res.Header.Get("Vary") != "Origin" {
				t.Errorf("Vary = %q", res.Header.Values("Vary"))
			}
		})
	}
	if _, ok := http.ResponseWriter(httptest.NewRecorder()).(http.Hijacker); ok {
		t.Fatal("the recorder is a Hijacker now")
	}
	corsRequest(corsApp(t, web.Config{Mounts: []web.Mount{{Path: "/api/raw", Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, ok := w.(http.Hijacker); ok {
			t.Error("a Hijacker that the server's writer is not")
		}
	})}}}), http.MethodGet, "/api/raw")
}

// A body over the limit is refused at once, and the connection closed, even if the client
// never sends the rest: under /api/, and behind a Middleware that wraps the writer.
func TestBodyTooLargeAnswersAtOnce(t *testing.T) {
	app := boot.New(core.App{}, web.New(web.Config{MaxBodyBytes: 32, Middleware: []func(http.Handler) http.Handler{middleware.Compress(gzip.BestSpeed)}}),
		mcp.New(mcp.Config{Path: "/api/mcp"}))
	app.HTTP("POST /api/echo").MCP("echo").Command(echoNote)
	app.HTTP("POST /echo").Command(echoNote)
	app.HTTP("POST /api/raw", web.MaxBody(32)).Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		}
	}))
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	for _, c := range []struct {
		path string
		sent int
	}{{"/api/echo", 60}, {"/echo", 60}, {"/api/raw", 60}, {"/api/mcp", 1<<20 + 1}} {
		body := strings.Repeat("a", c.sent) // and no more
		for name, rest := range map[string]string{
			"declared": fmt.Sprintf("Content-Length: %d\r\n\r\n%s", c.sent+100_000, body),
			"chunked":  fmt.Sprintf("Transfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", c.sent, body),
		} {
			t.Run(c.path+" "+name, func(t *testing.T) {
				var d net.Dialer
				conn, err := d.DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				if _, err := io.WriteString(conn, "POST "+c.path+" HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: application/json\r\n"+rest); err != nil {
					t.Fatal(err)
				}
				res, err := http.ReadResponse(bufio.NewReader(conn), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				if res.StatusCode != http.StatusRequestEntityTooLarge || !res.Close {
					t.Errorf("status = %d, connection closed = %v, want 413 and true", res.StatusCode, res.Close)
				}
			})
		}
	}
}

func TestCORSStreamsAsItGoes(t *testing.T) {
	first := make(chan struct{})
	app := boot.New(core.App{}, web.New(web.Config{}))
	app.HTTP("GET /api/feed").Stream(func(ctx context.Context, _ core.NoInput, s *core.Stream[streamItem]) core.NoErrors {
		if err := s.Send(streamItem{1}); err != nil {
			return err
		}
		select {
		case <-first: // the client has the first item before the second is sent
		case <-ctx.Done():
			return ctx.Err()
		}
		return core.NoErrors(s.Send(streamItem{2}))
	})
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second) // an item held back would wait forever
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/feed", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Origin", spa)
	res, err := srv.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	wantHeader(t, res.Header, "Access-Control-Allow-Origin", "*")
	lines := bufio.NewScanner(res.Body)
	for lines.Scan() && !strings.Contains(lines.Text(), `{"i":1}`) {
	}
	close(first)
	for lines.Scan() {
		if strings.Contains(lines.Text(), `{"i":2}`) {
			return
		}
	}
	t.Fatalf("no second item: %v", lines.Err())
}

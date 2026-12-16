package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
)

type routeID struct {
	ID string `json:"id"`
}

type routeSlug struct {
	Slug string `json:"slug"`
}

func echoRouteID(_ context.Context, in routeID) (string, core.NoErrors) {
	return in.ID, nil
}

func TestParamRouter(t *testing.T) {
	type repository struct {
		Repo string `json:"repo"`
		Org  string `json:"org"`
	}
	type userPost struct {
		PostID string `json:"postId"`
	}
	app, srv := build(t, Config{}, func(app *API) {
		app.HTTP("GET /jobs/{id}").Command(echoRouteID)
		app.HTTP("GET /orgs/{org}/repos/{repo}").Command(func(_ context.Context, in repository) (string, core.NoErrors) {
			return in.Org + "/" + in.Repo, nil
		})
		app.HTTP("GET /users/me").Command(func(context.Context, core.NoInput) (string, core.NoErrors) {
			return "static", nil
		})
		app.HTTP("GET /users/{id}").Command(echoRouteID)
		app.HTTP("GET /users/me/posts/{postId}").Command(func(_ context.Context, in userPost) (string, core.NoErrors) {
			return in.PostID, nil
		})
		app.HTTP("GET /users/{id}/profile").Command(echoRouteID)
		app.HTTP("GET /items/{id}/details").Command(echoRouteID)
		app.HTTP("GET /items/{slug}/edit").Command(func(_ context.Context, in routeSlug) (string, core.NoErrors) {
			return in.Slug, nil
		})
	})
	root := srv.paramRoutes[0]
	if root == nil || srv.disableParam[0] {
		t.Fatal("GET parameter router is inactive")
	}
	var vals [maxFastParams]string
	if allocs := testing.AllocsPerRun(100, func() {
		ep, n := root.match("/users/me/profile", &vals)
		if ep == nil || n != 1 || vals[0] != "me" {
			t.Fatalf("backtracking match = %v, %d, %q", ep, n, vals[0])
		}
	}); allocs != 0 {
		t.Fatalf("trie match allocated %.2f times per run", allocs)
	}

	h := handler(t, app)
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/jobs/42", `"42"`},
		{"/orgs/acme/repos/origo", `"acme/origo"`},
		{"/users/me", `"static"`},
		{"/users/alice", `"alice"`},
		{"/users/me/posts/12", `"12"`},
		{"/users/me/profile", `"me"`},
		{"/items/123/details", `"123"`},
		{"/items/my-slug/edit", `"my-slug"`},
		{"/jobs/a%2Fb", `"a/b"`},
		{"/jobs/a%20b", `"a b"`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			wantStatus(t, rec, http.StatusOK)
			if strings.Contains(tc.path, "%") && req.Pattern != "GET /jobs/{id}" {
				t.Fatalf("escaped path did not go through ServeMux: pattern = %q", req.Pattern)
			}
			if got := strings.TrimSpace(rec.Body.String()); got != tc.want {
				t.Fatalf("body = %q, want %q", got, tc.want)
			}
		})
	}

	// ServeMux treats a segment that decodes to exactly "/" as a trailing slash.
	wantStatus(t, do(h, http.MethodGet, "/jobs/%2F", ""), http.StatusNotFound)
	redirect := do(h, http.MethodGet, "/jobs//42", "")
	wantStatus(t, redirect, http.StatusTemporaryRedirect)
	if got := redirect.Header().Get("Location"); got != "/jobs/42" {
		t.Fatalf("Location = %q, want /jobs/42", got)
	}
	for _, tc := range []struct {
		path, allow string
		status      int
	}{
		{"/jobs", "", http.StatusNotFound},
		{"/jobs/42", "GET, HEAD", http.StatusMethodNotAllowed},
	} {
		rec := do(h, http.MethodPost, tc.path, "")
		wantStatus(t, rec, tc.status)
		if rec.Header().Get("Content-Type") != "application/problem+json" || rec.Header().Get("Allow") != tc.allow {
			t.Fatalf("%s headers = %v", tc.path, rec.Header())
		}
	}
}

func TestParamRouterHEAD(t *testing.T) {
	command := func(label string) func(context.Context, routeID) (string, core.NoErrors) {
		return func(ctx context.Context, in routeID) (string, core.NoErrors) {
			core.SetResponseHeader(ctx, "X-Route", label+in.ID)
			return in.ID, nil
		}
	}
	for _, explicit := range []bool{false, true} {
		name, want := "implicit", "get-42"
		if explicit {
			name, want = "explicit", "head-42"
		}
		t.Run(name, func(t *testing.T) {
			app, srv := build(t, Config{}, func(app *API) {
				app.HTTP("GET /jobs/{id}").Command(command("get-"))
				if explicit {
					app.HTTP("HEAD /jobs/{id}").Command(command("head-"))
				}
			})
			if srv.paramRoutes[1] == nil || srv.disableParam[1] {
				t.Fatal("HEAD parameter router is inactive")
			}
			server := httptest.NewServer(handler(t, app))
			defer server.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodHead, server.URL+"/jobs/42", nil)
			if err != nil {
				t.Fatal(err)
			}
			res, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if err != nil || len(body) != 0 || res.StatusCode != http.StatusOK || res.Header.Get("X-Route") != want {
				t.Fatalf("HEAD returned status %d, headers %v, body %q, error %v", res.StatusCode, res.Header, body, err)
			}
		})
	}
}

func TestParamRouterMuxPrecedence(t *testing.T) {
	echoSlug := func(_ context.Context, in routeSlug) (string, core.NoErrors) {
		return "slug:" + in.Slug, nil
	}
	mountAccepted := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})

	t.Run("docs_and_openapi", func(t *testing.T) {
		app, _ := build(t, Config{Docs: &DocsConfig{}}, func(app *API) {
			app.HTTP("GET /{slug}").Command(echoSlug)
		})
		h := handler(t, app)
		for _, tc := range []struct {
			path, contentType string
		}{
			{"/plain", "application/json"},
			{"/openapi.json", "application/json"},
			{"/docs", "text/html"},
		} {
			rec := do(h, http.MethodGet, tc.path, "")
			wantStatus(t, rec, http.StatusOK)
			if !strings.HasPrefix(rec.Header().Get("Content-Type"), tc.contentType) ||
				strings.Contains(rec.Body.String(), "slug:"+strings.TrimPrefix(tc.path, "/")) != (tc.path == "/plain") {
				t.Fatalf("%s returned headers %v, body %q", tc.path, rec.Header(), rec.Body.String())
			}
		}
	})

	t.Run("exact_mount_disjoint", func(t *testing.T) {
		app, srv := build(t, Config{}, func(app *API) {
			app.HTTP("GET /api/{slug}").Command(echoSlug)
		}, &mockMount{"/mcp", mountAccepted})
		h := handler(t, app)
		rec := do(h, http.MethodGet, "/api/plain", "")
		wantStatus(t, rec, http.StatusOK)
		if got := strings.TrimSpace(rec.Body.String()); got != `"slug:plain"` {
			t.Fatalf("/api/plain body = %q, want %q", got, `"slug:plain"`)
		}
		wantStatus(t, do(h, http.MethodGet, "/mcp", ""), http.StatusAccepted)
		wantStatus(t, do(h, http.MethodPost, "/mcp", ""), http.StatusAccepted)
		wantStatus(t, do(h, http.MethodGet, "/%6dcp", ""), http.StatusAccepted)
		if srv.disableParam[0] {
			t.Fatal("exact mount disabled unrelated parameter routes")
		}
	})

	t.Run("subtree_mount", func(t *testing.T) {
		app, _ := build(t, Config{}, func(app *API) {
			app.HTTP("GET /sub/{slug}").Command(echoSlug)
		}, &mockMount{"/sub/", mountAccepted})
		h := handler(t, app)
		rec := do(h, http.MethodGet, "/sub/plain", "")
		wantStatus(t, rec, http.StatusOK)
		if got := strings.TrimSpace(rec.Body.String()); got != `"slug:plain"` {
			t.Fatalf("/sub/plain body = %q, want %q", got, `"slug:plain"`)
		}
		wantStatus(t, do(h, http.MethodPost, "/sub/plain", ""), http.StatusAccepted)
		wantStatus(t, do(h, http.MethodGet, "/sub/a/b", ""), http.StatusAccepted)
	})

	t.Run("conflicting_exact_mount_rejected", func(t *testing.T) {
		app := boot.New(API{}, New(Config{}), &mockMount{"/mcp", mountAccepted})
		app.HTTP("GET /{slug}").Command(echoSlug)
		if err := app.Build(); err == nil {
			t.Fatal("Build() succeeded for conflicting exact mount and GET /{slug}, want error")
		}
	})
}

func TestParamRouterRawAndCatchAll(t *testing.T) {
	type rest struct {
		Rest string `json:"rest"`
	}
	app, srv := build(t, Config{}, func(app *API) {
		app.HTTP("GET /jobs/{id}").Command(echoRouteID)
		app.HTTP("GET /jobs/latest/{suffix...}").Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, r.PathValue("suffix"))
		}))
		app.HTTP("POST /files/{rest...}").Command(func(_ context.Context, in rest) (string, core.NoErrors) {
			return in.Rest, nil
		})
	})
	if !srv.disableParam[0] || !srv.disableParam[1] || !srv.disableParam[2] {
		t.Fatal("raw parameter and catch-all patterns must use ServeMux")
	}
	h := handler(t, app)
	raw := do(h, http.MethodGet, "/jobs/latest/a/b", "")
	wantStatus(t, raw, http.StatusOK)
	if got := raw.Body.String(); got != "a/b" {
		t.Fatalf("raw handler capture = %q, want a/b", got)
	}
	catchAll := do(h, http.MethodPost, "/files/a/b", "")
	wantStatus(t, catchAll, http.StatusOK)
	if got := strings.TrimSpace(catchAll.Body.String()); got != `"a/b"` {
		t.Fatalf("catch-all capture = %q, want a/b", got)
	}
}

func TestParamRouterLateResponseHeader(t *testing.T) {
	returned, done := make(chan struct{}), make(chan struct{})
	app, _ := build(t, Config{}, func(app *API) {
		app.HTTP("GET /jobs/{id}").Command(func(ctx context.Context, in routeID) (string, core.NoErrors) {
			if in.ID == "first" {
				go func() {
					defer close(done)
					<-returned
					core.SetResponseHeader(ctx, "X-Late", "discarded")
				}()
			}
			core.SetResponseHeader(ctx, "X-ID", in.ID)
			return in.ID, nil
		})
	})
	h := handler(t, app)
	first := do(h, http.MethodGet, "/jobs/first", "")
	close(returned)
	second := do(h, http.MethodGet, "/jobs/second", "")
	<-done
	for id, rec := range map[string]*httptest.ResponseRecorder{"first": first, "second": second} {
		wantStatus(t, rec, http.StatusOK)
		if rec.Header().Get("X-ID") != id || rec.Header().Get("X-Late") != "" {
			t.Fatalf("%s headers = %v", id, rec.Header())
		}
	}
}

func TestFastPathRequestPattern(t *testing.T) {
	type repoIn struct {
		Org  string `json:"org"`
		Repo string `json:"repo"`
	}
	type restIn struct {
		Rest string `json:"rest"`
	}

	var observedPattern string
	var rawInnerPattern string
	mw := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r)
			observedPattern = r.Pattern
		})
	}

	// Build two apps: one without wildcard (so param fast-path stays enabled)
	// and one with wildcard (ServeMux fallback) to test both dispatch paths.
	app, srv := build(t, Config{
		Docs:       &DocsConfig{},
		Middleware: []func(http.Handler) http.Handler{mw},
	}, func(app *API) {
		app.HTTP("GET /").Command(ok)
		app.HTTP("GET /ping").Command(ok)
		app.HTTP("POST /ping").Command(ok)
		app.HTTP("GET /exact/").Command(ok)
		app.HTTP("HEAD /explicit-static").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
		app.HTTP("GET /raw").Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rawInnerPattern = r.Pattern
			w.WriteHeader(http.StatusOK)
		}))
		app.HTTP("GET /jobs/{id}").Command(echoRouteID)
		app.HTTP("GET /orgs/{org}/repos/{repo}").Command(func(_ context.Context, in repoIn) (string, core.NoErrors) {
			return in.Org + "/" + in.Repo, nil
		})
		app.HTTP("GET /head-only/{id}").Command(echoRouteID)
		app.HTTP("HEAD /head-only/{id}").Command(echoRouteID)
	})
	if srv.paramRoutes[0] == nil || srv.disableParam[0] {
		t.Fatal("GET param fast-path should be active")
	}

	h := handler(t, app)
	cases := []struct {
		name        string
		method      string
		target      string
		wantStatus  int
		wantPattern string
	}{
		{"root static GET", http.MethodGet, "/", http.StatusOK, "GET /{$}"},
		{"static GET", http.MethodGet, "/ping", http.StatusOK, "GET /ping"},
		{"static POST", http.MethodPost, "/ping", http.StatusOK, "POST /ping"},
		{"static trailing slash", http.MethodGet, "/exact/", http.StatusOK, "GET /exact/{$}"},
		{"static implicit HEAD", http.MethodHead, "/ping", http.StatusOK, "GET /ping"},
		{"static explicit HEAD", http.MethodHead, "/explicit-static", http.StatusNoContent, "HEAD /explicit-static"},
		{"static raw GET", http.MethodGet, "/raw", http.StatusOK, "GET /raw"},
		{"param single GET", http.MethodGet, "/jobs/42", http.StatusOK, "GET /jobs/{id}"},
		{"param multi GET", http.MethodGet, "/orgs/acme/repos/origo", http.StatusOK, "GET /orgs/{org}/repos/{repo}"},
		{"param implicit HEAD", http.MethodHead, "/jobs/42", http.StatusOK, "GET /jobs/{id}"},
		{"param explicit HEAD", http.MethodHead, "/head-only/42", http.StatusOK, "HEAD /head-only/{id}"},
		{"escaped param ServeMux fallback", http.MethodGet, "/jobs/a%2Fb", http.StatusOK, "GET /jobs/{id}"},
		{"escaped static ServeMux fallback", http.MethodGet, "/%70ing", http.StatusOK, "GET /ping"},
		{"openapi GET", http.MethodGet, "/openapi.json", http.StatusOK, "GET /openapi.json"},
		{"openapi implicit HEAD", http.MethodHead, "/openapi.json", http.StatusOK, "GET /openapi.json"},
		{"docs GET", http.MethodGet, "/docs", http.StatusOK, "GET /docs"},
		{"docs implicit HEAD", http.MethodHead, "/docs", http.StatusOK, "GET /docs"},
		{"unmatched 404", http.MethodGet, "/does-not-exist", http.StatusNotFound, ""},
		{"unmatched 405", http.MethodDelete, "/ping", http.StatusMethodNotAllowed, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			observedPattern = "sentinel"
			req := httptest.NewRequest(tc.method, tc.target, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			wantStatus(t, rec, tc.wantStatus)
			if req.Pattern != tc.wantPattern {
				t.Errorf("req.Pattern = %q, want %q", req.Pattern, tc.wantPattern)
			}
			if observedPattern != tc.wantPattern {
				t.Errorf("middleware observed r.Pattern = %q, want %q", observedPattern, tc.wantPattern)
			}
		})
	}
	if rawInnerPattern != "GET /raw" {
		t.Errorf("raw handler observed r.Pattern = %q, want %q", rawInnerPattern, "GET /raw")
	}

	// Wildcard route (ServeMux fallback) also populates r.Pattern for outer middleware.
	wildApp, _ := build(t, Config{
		Middleware: []func(http.Handler) http.Handler{mw},
	}, func(app *API) {
		app.HTTP("GET /files/{rest...}").Command(func(_ context.Context, in restIn) (string, core.NoErrors) {
			return in.Rest, nil
		})
	})
	observedPattern = ""
	req := httptest.NewRequest(http.MethodGet, "/files/a/b/c.txt", nil)
	rec := httptest.NewRecorder()
	handler(t, wildApp).ServeHTTP(rec, req)
	wantStatus(t, rec, http.StatusOK)
	if req.Pattern != "GET /files/{rest...}" || observedPattern != "GET /files/{rest...}" {
		t.Errorf("wildcard pattern = %q (mw=%q), want %q", req.Pattern, observedPattern, "GET /files/{rest...}")
	}
}

// Middleware must see the same PathValue whether the trie or ServeMux routed
// the request, so both are compared with a plain ServeMux.
func TestPathValueMatchesServeMux(t *testing.T) {
	type repository struct {
		Org  string `json:"org"`
		Repo string `json:"repo"`
	}
	values := func(r *http.Request) string {
		return r.PathValue("org") + "|" + r.PathValue("repo")
	}
	var seen string
	app, srv := build(t, Config{Middleware: []func(http.Handler) http.Handler{func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r)
			seen = values(r)
		})
	}}}, func(app *API) {
		app.HTTP("GET /orgs/{org}/repos/{repo}").Command(func(_ context.Context, in repository) (string, core.NoErrors) {
			return in.Org + "|" + in.Repo, nil
		})
	})
	if srv.paramRoutes[0] == nil || srv.disableParam[0] {
		t.Fatal("GET parameter router is inactive")
	}
	var want string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /orgs/{org}/repos/{repo}", func(_ http.ResponseWriter, r *http.Request) { want = values(r) })
	h := handler(t, app)
	for _, path := range []string{
		"/orgs/acme/repos/origo",
		"/orgs/a.b/repos/c+d",
		"/orgs/caf%C3%A9/repos/%41",
		"/orgs/a%2Fb/repos/c%20d",
		"/orgs/a%252F/repos/x",
		"/%6Frgs/acme/repos/origo",
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			seen, want = "", ""
			mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, path, nil))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
			wantStatus(t, rec, http.StatusOK)
			if seen != want || want == "" {
				t.Errorf("%s %s: PathValue = %q, ServeMux has %q", method, path, seen, want)
			}
		}
	}
}

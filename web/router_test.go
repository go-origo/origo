package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/origo-go/origo/core"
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
		app := core.New(API{}, New(Config{}), &mockMount{"/mcp", mountAccepted})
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

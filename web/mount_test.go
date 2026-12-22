package web

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
)

func TestConfigMounts(t *testing.T) {
	t.Run("subtree_methods_and_own_404", func(t *testing.T) {
		sub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/sub/missing" {
				http.NotFound(w, r)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, r.Method+":"+r.URL.Path)
		})
		app, srv := build(t, Config{
			Mounts: []Mount{{Path: "/sub/", Handler: sub}},
		}, func(app *API) {
			app.HTTP("GET /ping").Command(ok)
		})
		if srv.paths != nil {
			t.Fatal("srv.paths should be nil after Build")
		}
		h := handler(t, app)
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
			rec := do(h, method, "/sub/a/b", "")
			wantStatus(t, rec, http.StatusAccepted)
			if got, want := rec.Body.String(), method+":/sub/a/b"; got != want {
				t.Errorf("%s /sub/a/b = %q, want %q", method, got, want)
			}
		}
		// Mounted handler's own 404 is not rewritten to problem+json.
		missing := do(h, http.MethodGet, "/sub/missing", "")
		wantStatus(t, missing, http.StatusNotFound)
		if strings.Contains(missing.Header().Get("Content-Type"), "problem+json") {
			t.Fatalf("mounted 404 was rewritten as problem+json: %v", missing.Header())
		}
		// Startup banner includes the configured mount.
		if banner := srv.startupBanner("127.0.0.1:8080", false); !strings.Contains(banner, "Mount") || !strings.Contains(banner, "/sub/") {
			t.Errorf("startup banner missing configured mount:\n%s", banner)
		}
	})

	t.Run("exact_path_mount", func(t *testing.T) {
		metrics := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, "metrics:"+r.Method)
		})
		app, srv := build(t, Config{
			Mounts: []Mount{{Path: "/metrics", Handler: metrics}},
		}, func(app *API) {
			app.HTTP("GET /jobs/{id}").Command(echoRouteID)
		})
		if srv.disableParam[0] {
			t.Fatal("disjoint exact mount should not disable param fast-path")
		}
		h := handler(t, app)
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
			rec := do(h, method, "/metrics", "")
			wantStatus(t, rec, http.StatusOK)
			if rec.Body.String() != "metrics:"+method {
				t.Errorf("%s /metrics = %q", method, rec.Body.String())
			}
		}
		// Exact mount does not match subpaths; origo emits problem+json 404.
		extra := do(h, http.MethodGet, "/metrics/extra", "")
		wantStatus(t, extra, http.StatusNotFound)
		if extra.Header().Get("Content-Type") != "application/problem+json" {
			t.Fatalf("expected problem+json 404 on /metrics/extra, got %q", extra.Header().Get("Content-Type"))
		}
		// Unrelated param route continues working.
		job := do(h, http.MethodGet, "/jobs/42", "")
		wantStatus(t, job, http.StatusOK)
		if strings.TrimSpace(job.Body.String()) != `"42"` {
			t.Fatalf("GET /jobs/42 = %q", job.Body.String())
		}
	})

	t.Run("file_server_and_nested_mux", func(t *testing.T) {
		assets := fstest.MapFS{
			"hello.txt": {Data: []byte("hello static")},
			"js/app.js": {Data: []byte("console.log(1)")},
		}
		legacyMux := http.NewServeMux()
		legacyMux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "legacy-ok")
		})
		legacyMux.HandleFunc("POST /items", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "legacy-created")
		})

		app, _ := build(t, Config{
			Mounts: []Mount{
				{Path: "/static/", Handler: http.StripPrefix("/static/", http.FileServer(http.FS(assets)))},
				{Path: "/legacy/", Handler: http.StripPrefix("/legacy", legacyMux)},
			},
		}, func(app *API) {
			app.HTTP("GET /ping").Command(ok)
		})
		h := handler(t, app)

		rec := do(h, http.MethodGet, "/static/hello.txt", "")
		wantStatus(t, rec, http.StatusOK)
		if rec.Body.String() != "hello static" {
			t.Fatalf("GET /static/hello.txt = %q", rec.Body.String())
		}
		js := do(h, http.MethodGet, "/static/js/app.js", "")
		wantStatus(t, js, http.StatusOK)
		if js.Body.String() != "console.log(1)" {
			t.Fatalf("GET /static/js/app.js = %q", js.Body.String())
		}
		wantStatus(t, do(h, http.MethodGet, "/static/nope.txt", ""), http.StatusNotFound)

		st := do(h, http.MethodGet, "/legacy/status", "")
		wantStatus(t, st, http.StatusOK)
		if st.Body.String() != "legacy-ok" {
			t.Fatalf("GET /legacy/status = %q", st.Body.String())
		}
		cr := do(h, http.MethodPost, "/legacy/items", "")
		wantStatus(t, cr, http.StatusCreated)
		if cr.Body.String() != "legacy-created" {
			t.Fatalf("POST /legacy/items = %q", cr.Body.String())
		}
	})

	t.Run("coexistence_with_static_param_and_root_fallback", func(t *testing.T) {
		subMount := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, "sub:"+r.Method+":"+r.URL.Path)
		})
		rootFallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTeapot)
			_, _ = io.WriteString(w, "fallback:"+r.URL.Path)
		})
		app, _ := build(t, Config{
			Mounts: []Mount{
				{Path: "/sub/", Handler: subMount},
				{Path: "/", Handler: rootFallback},
			},
		}, func(app *API) {
			app.HTTP("GET /ping").Command(ok)
			app.HTTP("GET /sub/item").Command(ok)
			app.HTTP("GET /sub/{id}").Command(echoRouteID)
			app.HTTP("GET /users/{id}").Command(echoRouteID)
		})
		h := handler(t, app)

		// Specific origo static and param routes win over mounted subtrees.
		wantStatus(t, do(h, http.MethodGet, "/ping", ""), http.StatusOK)
		wantStatus(t, do(h, http.MethodGet, "/sub/item", ""), http.StatusOK)
		paramRec := do(h, http.MethodGet, "/sub/42", "")
		wantStatus(t, paramRec, http.StatusOK)
		if strings.TrimSpace(paramRec.Body.String()) != `"42"` {
			t.Fatalf("GET /sub/42 = %q", paramRec.Body.String())
		}
		userRec := do(h, http.MethodGet, "/users/alice", "")
		wantStatus(t, userRec, http.StatusOK)
		if strings.TrimSpace(userRec.Body.String()) != `"alice"` {
			t.Fatalf("GET /users/alice = %q", userRec.Body.String())
		}

		// Non-matching methods or deeper subpaths go to /sub/.
		postSub := do(h, http.MethodPost, "/sub/item", "")
		wantStatus(t, postSub, http.StatusAccepted)
		if postSub.Body.String() != "sub:POST:/sub/item" {
			t.Fatalf("POST /sub/item = %q", postSub.Body.String())
		}
		deepSub := do(h, http.MethodGet, "/sub/a/b", "")
		wantStatus(t, deepSub, http.StatusAccepted)

		// Unmatched paths go to root fallback /.
		fb := do(h, http.MethodGet, "/anything/else", "")
		wantStatus(t, fb, http.StatusTeapot)
		if fb.Body.String() != "fallback:/anything/else" {
			t.Fatalf("fallback = %q", fb.Body.String())
		}
	})

	t.Run("middleware_and_cross_origin", func(t *testing.T) {
		mw := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Wrapped", "yes")
				next.ServeHTTP(w, r)
			})
		}
		app, _ := build(t, Config{
			Mounts: []Mount{{
				Path: "/admin/",
				Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, "admin")
				}),
			}},
			Middleware:  []func(http.Handler) http.Handler{mw},
			CrossOrigin: http.NewCrossOriginProtection(),
		}, func(app *API) {
			app.HTTP("GET /ping").Command(ok)
		})
		h := handler(t, app)

		rec := do(h, http.MethodGet, "/admin/panel", "")
		wantStatus(t, rec, http.StatusOK)
		if rec.Header().Get("X-Wrapped") != "yes" || rec.Body.String() != "admin" {
			t.Fatalf("GET /admin/panel = headers:%v body:%q", rec.Header(), rec.Body.String())
		}

		// Cross-site unsafe request to mounted handler is rejected by CrossOrigin.
		csrf := httptest.NewRequest(http.MethodPost, "/admin/panel", nil)
		csrf.Header.Set("Sec-Fetch-Site", "cross-site")
		csrfRec := httptest.NewRecorder()
		h.ServeHTTP(csrfRec, csrf)
		wantStatus(t, csrfRec, http.StatusForbidden)
	})
}

func TestConfigMountBuildErrors(t *testing.T) {
	noop := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	for _, tc := range []struct {
		name  string
		cfg   Config
		setup func(*API)
		extra []core.Channel
		want  string
	}{
		{
			name: "empty path",
			cfg:  Config{Mounts: []Mount{{Path: "", Handler: noop}}},
			want: "must not be empty",
		},
		{
			name: "missing leading slash",
			cfg:  Config{Mounts: []Mount{{Path: "metrics", Handler: noop}}},
			want: "must start with /",
		},
		{
			name: "nil handler",
			cfg:  Config{Mounts: []Mount{{Path: "/metrics", Handler: nil}}},
			want: "nil handler",
		},
		{
			name:  "command route collision",
			cfg:   Config{Mounts: []Mount{{Path: "/ping", Handler: noop}}},
			setup: func(app *API) { app.HTTP("GET /ping").Command(ok) },
			want:  "already used",
		},
		{
			name: "openapi route collision",
			cfg:  Config{Mounts: []Mount{{Path: "/openapi.json", Handler: noop}}},
			want: "already used",
		},
		{
			name: "docs route collision",
			cfg:  Config{Docs: &DocsConfig{}, Mounts: []Mount{{Path: "/docs", Handler: noop}}},
			want: "already used",
		},
		{
			name:  "channel mount collision",
			cfg:   Config{Mounts: []Mount{{Path: "/mcp", Handler: noop}}},
			extra: []core.Channel{&mockMount{"/mcp", noop}},
			want:  "already used",
		},
		{
			name: "duplicate config mount",
			cfg:  Config{Mounts: []Mount{{Path: "/metrics", Handler: noop}, {Path: "/metrics", Handler: noop}}},
			want: "already used",
		},
		{
			name: "servemux ambiguity with param route",
			cfg:  Config{Mounts: []Mount{{Path: "/metrics", Handler: noop}}},
			setup: func(app *API) {
				app.HTTP("GET /{x}").Command(func(_ context.Context, in pathX) (string, core.NoErrors) { return in.X, nil })
			},
			want: "conflicts",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := boot.New(API{}, append([]core.Channel{New(tc.cfg)}, tc.extra...)...)
			if tc.setup != nil {
				tc.setup(app)
			} else {
				app.HTTP("GET /health").Command(ok)
			}
			err := app.Build()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Build() = %v, want substring %q", err, tc.want)
			}
		})
	}
}

// With MCP mounted every request is copied to carry the app, and net/http removes the
// temporary files of a multipart form only from the request it made.
func TestMountedMultipartFilesAreRemoved(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	files := func() int {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Error(err)
		}
		return len(entries)
	}
	upload := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1); err != nil {
			t.Error(err)
		}
		if files() == 0 {
			t.Error("no temporary file")
		}
	})
	app, _ := build(t, Config{Mounts: []Mount{{Path: "/upload", Handler: upload}}}, func(*API) {},
		&mockMount{"/mcp", http.NotFoundHandler()})
	srv := httptest.NewServer(handler(t, app))
	defer srv.Close()

	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("f", "f.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write(bytes.Repeat([]byte("x"), 1024))
	_ = form.Close()
	res, err := srv.Client().Post(srv.URL+"/upload", form.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatal(res.Status)
	}
	// The removal may follow the response.
	for range 200 {
		if files() == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("%d temporary files left", files())
}

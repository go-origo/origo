package web_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
)

type hUnauthorized struct {
	core.Unauthenticated[hUnauthorized]
}

func TestHandlerBranchPrefixMiddlewareAndAuth(t *testing.T) {
	type ctxKey string
	type envTag string
	type authIn struct {
		Env   envTag `ext:"env"`
		Token string `http:"header=Authorization"`
	}

	var hits atomic.Int32
	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
	app.Decorate("env", envTag("prod"))
	app.OnBuild(func(info *core.Info) error {
		if v, ok := info.Value("requireAuth"); ok && v == true && info.Address("http") == "" {
			return errors.New("unexpected non-http route")
		}
		return nil
	})

	api := app.HTTP("/api").With(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		core.SetResponseHeader(ctx, "X-Log", "logged")
		return next(context.WithValue(ctx, ctxKey("trace"), "t-1"))
	}).Branch()

	authed := api.WithHTTP(func(ctx context.Context, in authIn, next core.Next) core.Err[hUnauthorized] {
		if in.Token != "Bearer secret" {
			core.SetResponseHeader(ctx, "WWW-Authenticate", "Bearer")
			return hUnauthorized{}
		}
		core.SetResponseHeader(ctx, "X-Auth", string(in.Env))
		return next(context.WithValue(ctx, ctxKey("user"), "alice"))
	}).Set("requireAuth", true).Branch()

	authed.HTTP("GET /files/{path...}").
		Doc(core.Doc{Summary: "Download file", OperationID: "downloadFile"}).
		Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			trace, _ := r.Context().Value(ctxKey("trace")).(string)
			user, _ := r.Context().Value(ctxKey("user")).(string)
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(r.URL.Path + "|" + r.PathValue("path") + "|" + trace + "|" + user))
		}))

	authed.HTTP("GET /exact/").Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("exact-ok"))
	}))

	authed.HTTP("GET /mixed").Command(func(context.Context, core.NoInput) (string, core.NoErrors) {
		return "typed", nil
	})
	authed.HTTP("POST /mixed").Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("raw-post"))
	}))

	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}

	// Unauthenticated request is blocked before http.Handler runs.
	unauth := doReq(h, http.MethodGet, "/api/files/dir/hello.txt", "")
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauth.Code)
	}
	if hits.Load() != 0 {
		t.Fatalf("raw handler ran %d times on unauthenticated request", hits.Load())
	}
	if got := unauth.Header().Get("Content-Type"); got != "application/problem+json" {
		t.Fatalf("unauth Content-Type = %q", got)
	}
	if got := unauth.Header().Get("WWW-Authenticate"); got != "Bearer" {
		t.Fatalf("WWW-Authenticate = %q", got)
	}
	if got := unauth.Header().Get("X-Log"); got != "logged" {
		t.Fatalf("X-Log = %q", got)
	}

	// Authenticated request propagates branch prefix, path values, middleware context, and headers.
	okRec := doReq(h, http.MethodGet, "/api/files/dir/hello.txt", "", "Authorization", "Bearer secret")
	if okRec.Code != http.StatusAccepted {
		t.Fatalf("auth status = %d, want 202; body=%s", okRec.Code, okRec.Body.String())
	}
	if hits.Load() != 1 {
		t.Fatalf("raw handler hits = %d, want 1", hits.Load())
	}
	if want := "/api/files/dir/hello.txt|dir/hello.txt|t-1|alice"; okRec.Body.String() != want {
		t.Fatalf("body = %q, want %q", okRec.Body.String(), want)
	}
	if okRec.Header().Get("X-Log") != "logged" || okRec.Header().Get("X-Auth") != "prod" {
		t.Fatalf("headers = %v", okRec.Header())
	}

	// Trailing slash raw handler matches exact path only.
	if rec := doReq(h, http.MethodGet, "/api/exact/", "", "Authorization", "Bearer secret"); rec.Code != http.StatusOK || rec.Body.String() != "exact-ok" {
		t.Fatalf("GET /api/exact/ = %d %q", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, http.MethodGet, "/api/exact/more", "", "Authorization", "Bearer secret"); rec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/exact/more = %d, want 404", rec.Code)
	}

	// Same path can mix typed command and raw handler across HTTP methods.
	if rec := doReq(h, http.MethodGet, "/api/mixed", "", "Authorization", "Bearer secret"); rec.Code != http.StatusOK || rec.Body.String() != `"typed"` {
		t.Fatalf("GET /api/mixed = %d %q", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, http.MethodPost, "/api/mixed", "", "Authorization", "Bearer secret"); rec.Code != http.StatusCreated || rec.Body.String() != "raw-post" {
		t.Fatalf("POST /api/mixed = %d %q", rec.Code, rec.Body.String())
	}

	// OnBuild can fail-closed on raw Handler routes missing auth metadata.
	failApp := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
	failApp.OnBuild(func(info *core.Info) error {
		if pub, ok := info.Value("public"); !ok || pub != true {
			return errors.New("route must opt into auth or public")
		}
		return nil
	})
	failApp.HTTP("GET /unprotected").Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	if err := failApp.Build(); err == nil || !strings.Contains(err.Error(), "must opt into auth or public") {
		t.Fatalf("Build() = %v, want OnBuild failure on raw handler", err)
	}
}

func TestHandlerMiddlewarePanicAndSkipRecovery(t *testing.T) {
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	t.Cleanup(func() { slog.SetDefault(prev) })

	var panicHits atomic.Int32
	var skipHits atomic.Int32

	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
	app.WithHTTP(func(ctx context.Context, _ core.NoInput, _ core.Next) core.NoErrors {
		core.SetResponseHeader(ctx, "X-Before-Panic", "yes")
		panic("boom")
	}).HTTP("GET /panic-mw").Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panicHits.Add(1)
	}))

	app.WithHTTP(func(context.Context, core.NoInput, core.Next) core.NoErrors {
		return nil // skips next
	}).HTTP("GET /skip-mw").Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		skipHits.Add(1)
	}))

	app.HTTP("GET /panic-after-write").Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("partial"))
		panic("after-write")
	}))

	app.WithHTTP(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		_ = next(ctx)
		panic("after-next")
	}).HTTP("GET /panic-post-mw").Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}

	panicRec := doReq(h, http.MethodGet, "/panic-mw", "")
	if panicRec.Code != http.StatusInternalServerError {
		t.Fatalf("panic-mw status = %d, want 500", panicRec.Code)
	}
	if panicHits.Load() != 0 {
		t.Fatalf("raw handler ran on middleware panic")
	}
	if got := panicRec.Header().Get("Content-Type"); got != "application/problem+json" {
		t.Fatalf("Content-Type = %q, want application/problem+json", got)
	}
	if got := panicRec.Header().Get("X-Before-Panic"); got != "yes" {
		t.Fatalf("X-Before-Panic = %q, want yes", got)
	}
	if strings.Contains(panicRec.Body.String(), "boom") {
		t.Fatalf("panic detail leaked: %s", panicRec.Body.String())
	}
	if p := decodeProblem(t, panicRec); p["code"] != "internal" {
		t.Fatalf("problem = %v", p)
	}

	skipRec := doReq(h, http.MethodGet, "/skip-mw", "")
	if skipRec.Code != http.StatusInternalServerError || skipHits.Load() != 0 {
		t.Fatalf("skip-mw = %d hits=%d", skipRec.Code, skipHits.Load())
	}
	if got := skipRec.Header().Get("Content-Type"); got != "application/problem+json" {
		t.Fatalf("skip-mw Content-Type = %q", got)
	}

	afterWrite := doReq(h, http.MethodGet, "/panic-after-write", "")
	if afterWrite.Code != http.StatusCreated || afterWrite.Body.String() != "partial" {
		t.Fatalf("panic-after-write = %d %q, want 201 partial", afterWrite.Code, afterWrite.Body.String())
	}

	postMW := doReq(h, http.MethodGet, "/panic-post-mw", "")
	if postMW.Code != http.StatusOK || postMW.Body.String() != "ok" {
		t.Fatalf("panic-post-mw = %d %q, want 200 ok", postMW.Code, postMW.Body.String())
	}
}

func TestHandlerPreservesUnreadBody(t *testing.T) {
	type uploadIn struct {
		Bucket string `json:"bucket" http:"query=bucket" validate:"required"`
		Key    string `http:"header=X-Upload-Key" validate:"required"`
	}

	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{MaxBodyBytes: 16}))
	app.WithHTTP(func(ctx context.Context, in uploadIn, next core.Next) core.NoErrors {
		core.SetResponseHeader(ctx, "X-Bucket", in.Bucket)
		return next(ctx)
	}).HTTP("POST /upload").Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", r.Header.Get("Content-Type"))
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(body)
	}))

	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}

	payload := bytes.Repeat([]byte{0x00, 0xff, 'A', 'B'}, 16) // 64 bytes > MaxBodyBytes(16)
	req := httptest.NewRequest(http.MethodPost, "/upload?bucket=assets", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Upload-Key", "k1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Bucket") != "assets" {
		t.Fatalf("X-Bucket = %q", rec.Header().Get("X-Bucket"))
	}
	if rec.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("Content-Type = %q", rec.Header().Get("Content-Type"))
	}
	if !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("raw body len=%d mismatch, want len=%d", rec.Body.Len(), len(payload))
	}
}

func TestHandlerRouteConflicts(t *testing.T) {
	noop := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	typedOK := func(context.Context, core.NoInput) (string, core.NoErrors) { return "ok", nil }

	for _, tc := range []struct {
		name  string
		cfg   web.Config
		extra []core.Channel
		setup func(*core.App)
		want  string
	}{
		{
			name: "typed command same method and path",
			setup: func(app *core.App) {
				app.HTTP("GET /dup").Command(typedOK)
				app.HTTP("GET /dup").Handler(noop)
			},
			want: "already used",
		},
		{
			name: "typed command wildcard conflict",
			setup: func(app *core.App) {
				app.HTTP("GET /items/{x}").Command(func(_ context.Context, _ struct {
					X string `json:"x"`
				}) (string, core.NoErrors) {
					return "", nil
				})
				app.HTTP("GET /items/{y}").Handler(noop)
			},
			want: "GET /items/{y}",
		},
		{
			name: "default openapi.json GET conflict",
			setup: func(app *core.App) {
				app.HTTP("GET /openapi.json").Handler(noop)
			},
			want: "already used",
		},
		{
			name: "default openapi.json POST conflict",
			setup: func(app *core.App) {
				app.HTTP("POST /openapi.json").Handler(noop)
			},
			want: "already used",
		},
		{
			name: "custom OpenAPIPath conflict",
			cfg:  web.Config{OpenAPIPath: "/spec.json"},
			setup: func(app *core.App) {
				app.HTTP("GET /spec.json").Handler(noop)
			},
			want: "already used",
		},
		{
			name: "docs path conflict",
			cfg:  web.Config{Docs: &web.DocsConfig{}},
			setup: func(app *core.App) {
				app.HTTP("GET /docs").Handler(noop)
			},
			want: "already used",
		},
		{
			name:  "mcp path conflict",
			extra: []core.Channel{mcp.New(mcp.Config{Path: "/mcp"})},
			setup: func(app *core.App) {
				app.HTTP("POST /mcp").Handler(noop)
			},
			want: "already used",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := core.New(channel.Key{}, core.App{}, append([]core.Channel{web.New(tc.cfg)}, tc.extra...)...)
			tc.setup(app)
			err := app.Build()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Build() = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestHandlerOmittedFromOpenAPISpec(t *testing.T) {
	type rawOnlyErr struct {
		core.Forbidden[rawOnlyErr]
	}
	type rawOnlyIn struct {
		SecretHeader string `http:"header=X-Raw-Only"`
	}

	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{Title: "Mixed", Version: "1.0"}))
	app.HTTP("GET /ping").Doc(core.Doc{Summary: "Ping", OperationID: "ping"}).Command(func(context.Context, core.NoInput) (string, core.NoErrors) {
		return "pong", nil
	})

	api := app.HTTP("/internal").WithHTTP(func(context.Context, rawOnlyIn, core.Next) core.Err[rawOnlyErr] {
		return nil
	}).Branch()
	api.HTTP("GET /events/{stream...}").
		Doc(core.Doc{Summary: "Secret Raw Stream", OperationID: "streamEvents"}).
		Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	api.HTTP("POST /hooks").Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	specBytes, err := web.Spec(app)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(specBytes, &doc); err != nil {
		t.Fatal(err)
	}
	paths, _ := doc["paths"].(map[string]any)
	if len(paths) != 1 || paths["/ping"] == nil {
		t.Fatalf("paths = %v, want only /ping", paths)
	}
	rawSpec := string(specBytes)
	for _, forbidden := range []string{"/internal", "streamEvents", "Secret Raw Stream", "/hooks", "X-Raw-Only", "raw_only_err"} {
		if strings.Contains(rawSpec, forbidden) {
			t.Fatalf("raw handler artifact %q leaked into OpenAPI spec:\n%s", forbidden, rawSpec)
		}
	}

	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	rec := doReq(h, http.MethodGet, "/openapi.json", "")
	if rec.Code != http.StatusOK || rec.Body.String() != rawSpec {
		t.Fatalf("/openapi.json response differed from Spec(app)")
	}
}

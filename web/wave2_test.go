package web_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
)

func mustHandler(t *testing.T, app web.App) http.Handler {
	t.Helper()
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestRawHandlerPanicBeforeWrite(t *testing.T) {
	app := boot.New(core.App{}, web.New(web.Config{}))
	app.HTTP("GET /panic-before-write").Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "7")
		panic("before-write")
	}))
	app.HTTP("GET /abort").Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	var flusher, hijacker bool
	app.HTTP("GET /types").Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, flusher = w.(http.Flusher)
		_, hijacker = w.(http.Hijacker)
	}))
	h := mustHandler(t, app)

	rec := doReq(h, http.MethodGet, "/panic-before-write", "")
	if rec.Code != http.StatusInternalServerError || rec.Header().Get("Content-Type") != "application/problem+json" {
		t.Fatalf("panic-before-write = %d %q, want 500 problem", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec.Header().Get("Content-Length") == "7" {
		t.Fatal("the handler's Content-Length leaked into the error")
	}

	doReq(h, http.MethodGet, "/types", "")
	if !flusher || hijacker { // httptest.ResponseRecorder flushes but can't hijack
		t.Fatalf("Flusher=%v Hijacker=%v, want true false", flusher, hijacker)
	}

	srv := httptest.NewServer(h)
	defer srv.Close()
	if res, err := http.Get(srv.URL + "/abort"); err == nil {
		_ = res.Body.Close()
		t.Fatalf("abort: got status %d, want a transport error", res.StatusCode)
	}
	res, err := http.Get(srv.URL + "/types")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if !flusher || !hijacker {
		t.Fatalf("real server: Flusher=%v Hijacker=%v, want both", flusher, hijacker)
	}
}

func TestBuildRejects(t *testing.T) {
	type bodyIn struct {
		Tenant string `json:"tenant"`
	}
	type dupIn struct {
		A string `json:"a" http:"query=q"`
		B string `json:"b" http:"query=q"`
	}
	type keyIn struct {
		Key string `json:"key"`
	}
	for name, c := range map[string]struct {
		setup func(*core.App)
		want  string
	}{
		"raw body": {func(a *core.App) {
			a.WithHTTP(func(ctx context.Context, _ bodyIn, next core.Next) core.NoErrors { return next(ctx) }).
				HTTP("POST /upload").Handler(http.NotFoundHandler())
		}, `field "tenant" would consume the request body`},
		"query alias": {func(a *core.App) {
			a.HTTP("GET /dup").Command(func(context.Context, dupIn) (string, core.NoErrors) { return "", nil })
		}, `both read the query parameter "q"`},
		"openapi path": {func(a *core.App) {
			a.HTTP("GET /files/{key}").Command(func(context.Context, keyIn) (string, core.NoErrors) { return "", nil })
			a.HTTP("GET /files/{key...}").Command(func(context.Context, keyIn) (string, core.NoErrors) { return "", nil })
		}, "GET /files/{key} is also documented at"},
	} {
		t.Run(name, func(t *testing.T) {
			app := boot.New(core.App{}, web.New(web.Config{}))
			c.setup(app)
			if err := app.Build(); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Build() = %v, want %q", err, c.want)
			}
		})
	}
}

func TestAttachTwice(t *testing.T) {
	srv := web.New(web.Config{})
	if err := boot.New(core.App{}, srv).Build(); err != nil {
		t.Fatal(err)
	}
	if err := boot.New(core.App{}, srv).Build(); err == nil || !strings.Contains(err.Error(), "already attached") {
		t.Fatalf("second Build() = %v, want already attached", err)
	}
}

func TestBodyNeedsJSONContentType(t *testing.T) {
	type in struct {
		Name string `json:"name"`
	}
	app := boot.New(core.App{}, web.New(web.Config{}))
	app.HTTP("POST /x").Command(func(_ context.Context, in in) (string, core.NoErrors) { return in.Name, nil })
	h := mustHandler(t, app)
	req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"name":"a"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("no Content-Type = %d, want 415", rec.Code)
	}
}

type noContentOut struct {
	Status int    `http:"status=200,204"`
	Text   string `result:"*"`
}

type bytesOut struct {
	Type string `http:"header=Content-Type" default:"application/octet-stream"`
	Data []byte `result:"*"`
}

type ptrSliceOut struct {
	Tags    *[]string       `http:"header=X-Tag"`
	Missing *[]string       `http:"header=X-Missing" default:"none"`
	Cookies *[]*http.Cookie `http:"header=Set-Cookie"`
	More    *[]http.Cookie  `http:"header=Set-Cookie"`
	Unused  *[]*http.Cookie `http:"header=Set-Cookie"`
	Empty   *[]string       `http:"header=X-Empty"`
	Text    string          `result:"*"`
}

func TestReplyBodies(t *testing.T) {
	app := boot.New(core.App{}, web.New(web.Config{}))
	app.HTTP("GET /none").Command(func(context.Context, core.NoInput) (noContentOut, core.NoErrors) {
		return noContentOut{Status: 204, Text: "dropped"}, nil
	})
	app.HTTP("GET /bytes").Command(func(context.Context, core.NoInput) (bytesOut, core.NoErrors) {
		return bytesOut{Data: []byte("abc")}, nil
	})
	app.HTTP("GET /ptr").Command(func(context.Context, core.NoInput) (ptrSliceOut, core.NoErrors) {
		tags := []string{"a", "b"}
		return ptrSliceOut{
			Tags:    &tags,
			Cookies: &[]*http.Cookie{{Name: "c1", Value: "1"}},
			More:    &[]http.Cookie{{Name: "c2", Value: "2"}},
			Empty:   &[]string{},
		}, nil
	})
	h := mustHandler(t, app)

	rec := doReq(h, http.MethodGet, "/none", "")
	if rec.Code != 204 || rec.Body.Len() != 0 || rec.Header().Get("Content-Type") != "" {
		t.Fatalf("204 = %d %q %q", rec.Code, rec.Body, rec.Header().Get("Content-Type"))
	}
	rec = doReq(h, http.MethodGet, "/bytes", "")
	if rec.Body.String() != "abc" || rec.Header().Get("Content-Length") != "3" {
		t.Fatalf("bytes = %q Content-Length %q", rec.Body, rec.Header().Get("Content-Length"))
	}
	rec = doReq(h, http.MethodGet, "/ptr", "")
	hd := rec.Header()
	if got := hd.Values("X-Tag"); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("X-Tag = %q", got)
	}
	if hd.Get("X-Missing") != "none" || hd.Get("X-Empty") != "" {
		t.Errorf("X-Missing = %q, X-Empty = %q", hd.Get("X-Missing"), hd.Get("X-Empty"))
	}
	if got := strings.Join(hd.Values("Set-Cookie"), ";"); !strings.Contains(got, "c1=1") || !strings.Contains(got, "c2=2") {
		t.Errorf("Set-Cookie = %q", got)
	}
}

func TestOpenAPIHeadersAndNoContent(t *testing.T) {
	type in struct {
		Auth   string `http:"header=Authorization"`
		Accept string `http:"header=accept"`
		Trace  string `http:"header=X-Trace"`
	}
	app := boot.New(core.App{}, web.New(web.Config{}))
	app.HTTP("GET /x").Command(func(context.Context, in) (noContentOut, core.NoErrors) { return noContentOut{}, nil })
	spec, err := web.Spec(app)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				Name string `json:"name"`
			} `json:"parameters"`
			Responses map[string]map[string]any `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(spec, &doc); err != nil {
		t.Fatal(err)
	}
	op := doc.Paths["/x"]["get"]
	if len(op.Parameters) != 1 || op.Parameters[0].Name != "X-Trace" {
		t.Errorf("parameters = %+v, want only X-Trace", op.Parameters)
	}
	if _, ok := op.Responses["204"]["content"]; ok {
		t.Errorf("204 has content: %v", op.Responses["204"])
	}
	if _, ok := op.Responses["200"]["content"]; !ok {
		t.Errorf("200 has no content: %v", op.Responses["200"])
	}
}

func TestDocsSecurityHeaders(t *testing.T) {
	h := web.SwaggerUI(web.SwaggerConfig{BundleIntegrity: "sha384-abc"})(web.DocsInfo{SpecURL: "/openapi.json"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/docs", nil))
	body := rec.Body.String()
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("no nosniff")
	}
	csp := rec.Header().Get("Content-Security-Policy")
	_, script, _ := strings.Cut(body, "<script>")
	script, _, _ = strings.Cut(script, "</script>")
	sum := sha256.Sum256([]byte(script))
	for _, want := range []string{"'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'", "https://unpkg.com", "default-src 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	if _, scripts, _ := strings.Cut(csp, "script-src"); strings.Contains(strings.Split(scripts, ";")[0], "unsafe") {
		t.Errorf("scripts allow unsafe-inline: %q", csp)
	}
	if !strings.Contains(body, `integrity="sha384-abc" crossorigin="anonymous"`) || !strings.Contains(body, "swagger-ui-dist@5.21.0/") {
		t.Errorf("page: %s", body)
	}
}

type ctxKey struct{}

func TestServeKeepsContextValues(t *testing.T) {
	ready := make(chan string, 1)
	app := boot.New(core.App{}, web.New(web.Config{
		Addr: "127.0.0.1:0", DisableStartupMessage: true, WriteTimeout: time.Minute, MaxHeaderBytes: 4096,
		OnReady: func(addr string) { ready <- addr },
	}))
	app.HTTP("GET /v").Command(func(ctx context.Context, _ core.NoInput) (string, core.NoErrors) {
		v, _ := ctx.Value(ctxKey{}).(string)
		return v, nil
	})
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "kept"))
	done := make(chan error, 1)
	go func() { done <- app.Exec(ctx) }()
	defer func() { cancel(); <-done }()
	addr := <-ready
	res, err := http.Get("http://" + addr + "/v")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if string(b) != `"kept"` {
		t.Fatalf("body = %s", b)
	}
}

func TestCrossOrigin(t *testing.T) {
	type in struct {
		Name string `json:"name"`
	}
	app := boot.New(core.App{}, web.New(web.Config{CrossOrigin: http.NewCrossOriginProtection()}))
	app.HTTP("POST /x").Command(func(_ context.Context, in in) (string, core.NoErrors) { return in.Name, nil })
	h := mustHandler(t, app)
	if rec := doReq(h, http.MethodPost, "/x", `{"name":"a"}`, "Sec-Fetch-Site", "cross-site"); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site = %d, want 403", rec.Code)
	}
	if rec := doReq(h, http.MethodPost, "/x", `{"name":"a"}`, "Sec-Fetch-Site", "same-origin"); rec.Code != http.StatusOK {
		t.Fatalf("same-origin = %d, want 200", rec.Code)
	}
}

// A mounted MCP endpoint decides about cross-origin requests with its own origins.
func TestCrossOriginLeavesMCPToItsOrigins(t *testing.T) {
	const origin = "http://localhost:5173"
	denied := http.NewCrossOriginProtection()
	denied.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	for _, tc := range []struct {
		cop    *http.CrossOriginProtection
		status int
	}{{nil, http.StatusForbidden}, {denied, http.StatusTeapot}} {
		app := boot.New(core.App{}, web.New(web.Config{CrossOrigin: tc.cop}),
			mcp.New(mcp.Config{Path: "/mcp", AllowedOrigins: []string{origin}}))
		app.HTTP("POST /x").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
		h := mustHandler(t, app)
		post := func(path, from string) int {
			return doReq(h, http.MethodPost, "http://localhost"+path, `{"jsonrpc":"2.0","id":1,"method":"ping"}`,
				"Content-Type", "application/json", "Origin", from, "Sec-Fetch-Site", "cross-site").Code
		}
		if got := post("/mcp", origin); got != http.StatusOK {
			t.Errorf("listed origin on MCP = %d, want 200", got)
		}
		if got := post("/mcp", "http://evil.example"); got != http.StatusForbidden {
			t.Errorf("unlisted origin on MCP = %d, want 403", got)
		}
		if got := post("/x", origin); got != tc.status {
			t.Errorf("MCP origin on a route = %d, want %d", got, tc.status)
		}
	}
}

func TestCrossOriginDefaultAndOptOut(t *testing.T) {
	type in struct {
		Name string `json:"name"`
	}
	build := func(cfg web.Config) http.Handler {
		app := boot.New(core.App{}, web.New(cfg))
		app.HTTP("POST /x").Command(func(_ context.Context, in in) (string, core.NoErrors) { return in.Name, nil })
		return mustHandler(t, app)
	}
	h := build(web.Config{})
	if rec := doReq(h, http.MethodPost, "/x", `{"name":"a"}`, "Sec-Fetch-Site", "cross-site"); rec.Code != http.StatusForbidden {
		t.Fatalf("default cross-site = %d, want 403", rec.Code)
	}
	if rec := doReq(h, http.MethodPost, "/x", `{"name":"a"}`, "Sec-Fetch-Site", "same-origin"); rec.Code != http.StatusOK {
		t.Fatalf("default same-origin = %d, want 200", rec.Code)
	}
	off := build(web.Config{DisableCrossOrigin: true})
	if rec := doReq(off, http.MethodPost, "/x", `{"name":"a"}`, "Sec-Fetch-Site", "cross-site"); rec.Code != http.StatusOK {
		t.Fatalf("disabled cross-site = %d, want 200", rec.Code)
	}
	both := boot.New(core.App{}, web.New(web.Config{CrossOrigin: http.NewCrossOriginProtection(), DisableCrossOrigin: true}))
	if err := both.Build(); err == nil || !strings.Contains(err.Error(), "DisableCrossOrigin") {
		t.Fatalf("both CrossOrigin and DisableCrossOrigin: %v", err)
	}
}

package web

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/openapi"
)

func TestTrailingSlashIsExact(t *testing.T) {
	app := fullApp(t, Config{})
	h := handler(t, app)
	wantStatus(t, do(h, "GET", "/files/", ""), 200)
	wantStatus(t, do(h, "GET", "/files/x", ""), 404)
	spec, err := Spec(app)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(spec), "{$}") || !strings.Contains(string(spec), `"/files/"`) {
		t.Errorf("spec paths are not clean: %s", spec)
	}
}

func TestRouteConflict(t *testing.T) {
	app := core.New(channel.Key{}, API{}, New(Config{}))
	app.HTTP("GET /a/{x}").Command(func(context.Context, pathX) (string, core.NoErrors) { return "", nil })
	app.HTTP("GET /a/{y}").Command(func(context.Context, pathY) (string, core.NoErrors) { return "", nil })
	err := app.Build()
	if err == nil || !strings.Contains(err.Error(), "routing_test.go:") || !strings.Contains(err.Error(), "GET /a/{y}") {
		t.Fatalf("Build() = %v, want a conflict at the command's line", err)
	}
}

func TestUnicodePathParameters(t *testing.T) {
	type bookIn struct {
		Título string `json:"título"`
	}
	type fileIn struct {
		Ruta string `json:"ruta"`
	}
	app, _ := build(t, Config{}, func(app *API) {
		app.HTTP("GET /libros/{título}").Command(func(_ context.Context, in bookIn) (bookIn, core.NoErrors) {
			return in, nil
		})
		app.HTTP("GET /archivos/{ruta...}").Command(func(_ context.Context, in fileIn) (fileIn, core.NoErrors) {
			return in, nil
		})
	})
	h := handler(t, app)
	rec := do(h, http.MethodGet, "/libros/quijote", "")
	wantStatus(t, rec, http.StatusOK)
	if got := decode(t, rec)["título"]; got != "quijote" {
		t.Fatalf("título = %v, want quijote", got)
	}
	rec = do(h, http.MethodGet, "/archivos/a/b/c.txt", "")
	wantStatus(t, rec, http.StatusOK)
	if got := decode(t, rec)["ruta"]; got != "a/b/c.txt" {
		t.Fatalf("ruta = %v, want a/b/c.txt", got)
	}
	specBytes, err := Spec(app)
	if err != nil {
		t.Fatal(err)
	}
	var doc openapi.Document
	if err := json.Unmarshal(specBytes, &doc); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		name string
	}{
		{"/libros/{título}", "título"},
		{"/archivos/{ruta}", "ruta"},
	} {
		op := doc.Paths[tc.path]["get"]
		if op == nil || len(op.Parameters) != 1 || op.Parameters[0].Name != tc.name || op.Parameters[0].In != "path" {
			t.Fatalf("openapi path %s = %#v", tc.path, op)
		}
	}
}

func TestStaticRoutingAndMuxSemantics(t *testing.T) {
	m := &mockMount{"/sub/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, "mounted:"+r.Method+":"+r.URL.Path)
	})}

	var streamFlusher, streamHijacker, streamDeadlineOK bool
	app, srv := build(t, Config{}, func(app *API) {
		app.HTTP("HEAD /head-first").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
		app.HTTP("GET /head-first").Command(ok)

		app.HTTP("GET /get-first").Command(ok)
		app.HTTP("HEAD /get-first").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})

		app.HTTP("GET /ping").Command(ok)
		app.HTTP("GET /exact/").Command(ok)
		app.HTTP("GET /sub/item").Command(ok)
		app.HTTP("GET /stream/{id}").Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, streamFlusher = w.(http.Flusher)
			_, streamHijacker = w.(http.Hijacker)
			rc := http.NewResponseController(w)
			streamDeadlineOK = rc.SetWriteDeadline(time.Now().Add(time.Second)) == nil
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "stream:"+r.PathValue("id"))
		}))
	}, m)

	if srv.staticRoutes[methodIndex(http.MethodHead)]["/head-first"] == srv.staticRoutes[methodIndex(http.MethodGet)]["/head-first"] {
		t.Fatal("GET /head-first overwrote explicit HEAD /head-first in staticRoutes")
	}
	if srv.staticRoutes[methodIndex(http.MethodHead)]["/get-first"] == srv.staticRoutes[methodIndex(http.MethodGet)]["/get-first"] {
		t.Fatal("explicit HEAD /get-first did not override implicit GET->HEAD in staticRoutes")
	}
	if srv.staticRoutes[methodIndex(http.MethodHead)]["/ping"] != srv.staticRoutes[methodIndex(http.MethodGet)]["/ping"] {
		t.Fatal("GET /ping did not populate HEAD /ping in staticRoutes")
	}
	if _, ok := srv.staticRoutes[methodIndex(http.MethodGet)]["/sub/item"]; ok {
		t.Fatal("Mount(/sub/) did not drop overlapping static route /sub/item")
	}

	h := handler(t, app)
	// Explicit HEAD returns 204 (from HEAD handler), implicit HEAD returns 200 (from GET handler).
	wantStatus(t, do(h, http.MethodHead, "/head-first", ""), http.StatusNoContent)
	wantStatus(t, do(h, http.MethodHead, "/get-first", ""), http.StatusNoContent)
	wantStatus(t, do(h, http.MethodHead, "/ping", ""), http.StatusOK)

	// Mounted subtree + overlapping command route preserve ServeMux precedence.
	wantStatus(t, do(h, http.MethodGet, "/sub/item", ""), http.StatusOK)
	postSub := do(h, http.MethodPost, "/sub/item", "")
	wantStatus(t, postSub, http.StatusAccepted)
	if postSub.Body.String() != "mounted:POST:/sub/item" {
		t.Fatalf("POST /sub/item = %q", postSub.Body.String())
	}

	// Trailing slash static route keeps exact-only + redirect semantics.
	wantStatus(t, do(h, http.MethodGet, "/exact/", ""), http.StatusOK)
	wantStatus(t, do(h, http.MethodGet, "/exact/more", ""), http.StatusNotFound)
	redir := do(h, http.MethodGet, "/exact", "")
	if redir.Code != http.StatusTemporaryRedirect || redir.Header().Get("Location") != "/exact/" {
		t.Fatalf("GET /exact = %d Location=%q", redir.Code, redir.Header().Get("Location"))
	}

	// Unclean paths always fall back to s.mux for canonical redirects.
	for _, tc := range []struct {
		rawPath string
		wantLoc string
	}{
		{"/a/../ping", "/ping"},
		{"/./ping", "/ping"},
		{"//ping", "/ping"},
		{"/ping/.", "/ping"},
		{"/ping/..", "/"},
	} {
		rec := do(h, http.MethodGet, tc.rawPath, "")
		if rec.Code/100 != 3 || rec.Header().Get("Location") != tc.wantLoc {
			t.Fatalf("GET %s = %d Location=%q, want redirect to %s", tc.rawPath, rec.Code, rec.Header().Get("Location"), tc.wantLoc)
		}
	}

	// Percent-encoded static path goes through ServeMux too.
	encReq := httptest.NewRequest(http.MethodGet, "/%70ing", nil)
	encRec := httptest.NewRecorder()
	h.ServeHTTP(encRec, encReq)
	wantStatus(t, encRec, http.StatusOK)

	// Escaped slash %2F must not match /sub/item.
	escSlashReq := httptest.NewRequest(http.MethodGet, "/sub%2Fitem", nil)
	escSlashRec := httptest.NewRecorder()
	h.ServeHTTP(escSlashRec, escSlashReq)
	wantStatus(t, escSlashRec, http.StatusNotFound)

	// OPTIONS * keeps net/http ServeMux handling.
	optReq := httptest.NewRequest(http.MethodOptions, "/", nil)
	optReq.RequestURI = "*"
	optRec := httptest.NewRecorder()
	h.ServeHTTP(optRec, optReq)
	wantStatus(t, optRec, http.StatusBadRequest)
	if optRec.Header().Get("Connection") != "close" {
		t.Fatalf("OPTIONS * Connection = %q, want close", optRec.Header().Get("Connection"))
	}

	// 404/405 keep nosniff and problem+json, and HEAD 405 has no body.
	notAllowed := do(h, http.MethodDelete, "/ping", "")
	wantStatus(t, notAllowed, http.StatusMethodNotAllowed)
	if notAllowed.Header().Get("X-Content-Type-Options") != "nosniff" || notAllowed.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("405 headers = %v", notAllowed.Header())
	}
	head405 := do(h, http.MethodHead, "/exact/more", "")
	wantStatus(t, head405, http.StatusNotFound)
	if head405.Body.Len() != 0 || head405.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("HEAD 404 = len:%d headers:%v", head405.Body.Len(), head405.Header())
	}

	// probeWriter unwraps to the untouched real ResponseWriter on parameterized routes.
	ts := httptest.NewServer(h)
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/stream/42")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "stream:42" {
		t.Fatalf("GET /stream/42 = %d %q", resp.StatusCode, body)
	}
	if !streamFlusher || !streamHijacker || !streamDeadlineOK {
		t.Fatalf("stream capabilities: flusher=%v hijacker=%v deadline=%v", streamFlusher, streamHijacker, streamDeadlineOK)
	}
}

func TestStripRegisteredAt(t *testing.T) {
	re := regexp.MustCompile(` \(registered at [^)]*\)`)
	cases := []string{
		"",
		"pattern conflicts with another",
		"pattern A (registered at foo.go:10) conflicts",
		"pattern A (registered at foo.go:10) conflicts with B (registered at bar.go:20)",
		" (registered at a) (registered at b)",
		"empty parens (registered at ) done",
		"unclosed (registered at foo.go:10",
		"first (registered at a.go:1) then unclosed (registered at b.go:2",
		"nested (registered at x (registered at y) z",
		"multiline (registered at line1\nline2) end",
		"no leading space(registered at foo.go:1)",
	}
	for _, s := range cases {
		want := re.ReplaceAllString(s, "")
		if got := stripRegisteredAt(s); got != want {
			t.Errorf("stripRegisteredAt(%q) = %q, want %q", s, got, want)
		}
	}
}

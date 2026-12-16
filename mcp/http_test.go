package mcp_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
)

func TestSessionLifecycle(t *testing.T) {
	h := httpServer(t, mcp.Config{})
	sid := post(h, initReq).Header().Get("Mcp-Session-Id")
	if len(sid) < 16 || sid == post(h, initReq).Header().Get("Mcp-Session-Id") {
		t.Fatalf("weak or repeated session id %q", sid)
	}
	if w := post(h, callReq("zeta_noop", `{}`), "Mcp-Session-Id", sid); w.Code != 200 || parse(t, w.Body.Bytes()).Error != nil {
		t.Fatalf("call with session: %d %s", w.Code, w.Body)
	}
	if w := post(h, callReq("zeta_noop", `{}`), "Mcp-Session-Id", "bogus"); w.Code != http.StatusNotFound {
		t.Fatalf("unknown session = %d", w.Code)
	}
	if w := do(h, http.MethodDelete, ""); w.Code != http.StatusBadRequest {
		t.Fatalf("DELETE without id = %d", w.Code)
	}
	if w := do(h, http.MethodDelete, "", "Mcp-Session-Id", "bogus"); w.Code != http.StatusNotFound {
		t.Fatalf("DELETE unknown = %d", w.Code)
	}
	if w := do(h, http.MethodDelete, "", "Mcp-Session-Id", sid); w.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d", w.Code)
	}
	if w := post(h, callReq("zeta_noop", `{}`), "Mcp-Session-Id", sid); w.Code != http.StatusNotFound {
		t.Fatalf("call after close = %d", w.Code)
	}
	if w := do(h, http.MethodDelete, "", "Mcp-Session-Id", sid); w.Code != http.StatusNotFound {
		t.Fatalf("second DELETE = %d", w.Code)
	}
}

func TestRequireInitialize(t *testing.T) {
	h := httpServer(t, mcp.Config{RequireInitialize: true})
	ping := `{"jsonrpc":"2.0","id":9,"method":"ping"}`
	if w := post(h, ping); w.Code != http.StatusOK || parse(t, w.Body.Bytes()).Error != nil {
		t.Fatalf("ping before initialize = %d, %s", w.Code, w.Body)
	}
	for _, body := range []string{listReq, callReq("zeta_noop", `{}`)} {
		w := post(h, body)
		if w.Code != http.StatusOK {
			t.Fatalf("%s without session = %d", body, w.Code)
		}
		wantCode(t, w.Body.Bytes(), -32002)
	}
	w := post(h, initReq)
	sid := w.Header().Get("Mcp-Session-Id")
	if w.Code != 200 || sid == "" {
		t.Fatalf("initialize = %d", w.Code)
	}
	if w := post(h, listReq, "Mcp-Session-Id", sid); w.Code != 200 || parse(t, w.Body.Bytes()).Error != nil {
		t.Fatalf("tools/list with session = %d %s", w.Code, w.Body)
	}

	out := stdio(t, mcp.Config{RequireInitialize: true}, listReq, callReq("zeta_noop", `{}`), initReq, listReq, callReq("zeta_noop", `{}`))
	if len(out) != 5 {
		t.Fatalf("stdio output = %q", out)
	}
	wantCode(t, []byte(out[0]), -32002)
	wantCode(t, []byte(out[1]), -32002)
	for _, line := range out[2:] {
		if parse(t, []byte(line)).Error != nil {
			t.Fatalf("after initialize: %s", line)
		}
	}
	out = stdio(t, mcp.Config{RequireInitialize: true}, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if parse(t, []byte(out[0])).Error != nil {
		t.Fatalf("ping = %q", out)
	}
}

func TestOrigin(t *testing.T) {
	h := httpServer(t, mcp.Config{AllowedHosts: []string{"api.example.com"}, AllowedOrigins: []string{"https://app.example.com", "http://Other.Example:8080"}})
	for origin, want := range map[string]int{
		"":                               200,
		"http://localhost:8080":          200,
		"http://localhost:3000":          403,
		"https://localhost":              403,
		"http://127.0.0.1:8080":          403,
		"http://[::1]:8080":              403,
		"https://app.example.com":        200,
		"HTTPS://APP.EXAMPLE.COM":        200,
		"http://other.example:8080":      200,
		"https://evil.example":           403,
		"http://localhost.evil.example":  403,
		"http://127.0.0.1.evil.example":  403,
		"http://app.example.com":         403,
		"https://app.example.com:444":    403,
		"null":                           403,
		"file://localhost":               403,
		"ftp://localhost":                403,
		"http://evil.example#@localhost": 403,
	} {
		hdr := []string{"Host", "localhost:8080"}
		if origin != "" {
			hdr = append(hdr, "Origin", origin)
		}
		if w := post(h, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, hdr...); w.Code != want {
			t.Errorf("Origin %q = %d, want %d", origin, w.Code, want)
		}
	}
	for origin, want := range map[string]int{
		"http://localhost:3000":   http.StatusForbidden,
		"https://API.EXAMPLE.COM": http.StatusOK,
	} {
		w := post(h, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Host", "api.example.com", "Origin", origin)
		if w.Code != want {
			t.Errorf("Origin %q on api.example.com = %d, want %d", origin, w.Code, want)
		}
	}
	if w := do(h, http.MethodDelete, "", "Origin", "https://evil.example", "Mcp-Session-Id", "x"); w.Code != 403 {
		t.Fatalf("DELETE with a bad origin = %d", w.Code)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	h := httpServer(t, mcp.Config{})
	for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodHead, http.MethodOptions} {
		w := do(h, m, "")
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "POST, DELETE" {
			t.Errorf("%s = %d, Allow %q", m, w.Code, w.Header().Get("Allow"))
		}
	}
}

func TestBodyLimit(t *testing.T) {
	h := httpServer(t, mcp.Config{})
	big := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":"` + strings.Repeat("a", 1<<20) + `"}}`
	if w := post(h, big); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("big body = %d", w.Code)
	}
	r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", io.NopCloser(errReader{}))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unreadable body = %d", w.Code)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestMountHTTP(t *testing.T) {
	_, srv := newApp(t, mcp.Config{Path: "/mcp"})
	path, h := srv.MountHTTP(channel.Key{})
	if path != "/mcp" || h == nil {
		t.Fatalf("MountHTTP = %q, %v", path, h)
	}
	if w := post(h, listReq); w.Code != 200 || !strings.Contains(w.Body.String(), "echo") {
		t.Fatalf("mounted handler = %d %s", w.Code, w.Body)
	}
	_, srv = newApp(t, mcp.Config{})
	if path, h := srv.MountHTTP(channel.Key{}); path != "" || h != nil {
		t.Fatalf("MountHTTP without Path = %q, %v", path, h)
	}
	_, srv = newApp(t, mcp.Config{Path: "-"})
	if path, h := srv.MountHTTP(channel.Key{}); path != "" || h != nil {
		t.Fatalf("MountHTTP with Path \"-\" = %q, %v", path, h)
	}
	var _ channel.HTTPMounter = srv
}

func TestHandlerErrors(t *testing.T) {
	app := boot.New(core.App{})
	if _, err := mcp.Handler(app); err == nil {
		t.Fatal("Handler without the mcp channel must fail")
	}
}

func TestSessionTTLConfig(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := httpServer(t, mcp.Config{SessionTTL: 25 * time.Millisecond})
		w := post(h, initReq)
		sid := w.Header().Get("Mcp-Session-Id")
		if w.Code != http.StatusOK || sid == "" {
			t.Fatalf("initialize = %d %q", w.Code, sid)
		}
		time.Sleep(25*time.Millisecond + time.Nanosecond)
		if w := post(h, `{"jsonrpc":"2.0","id":2,"method":"ping"}`, "Mcp-Session-Id", sid); w.Code != http.StatusNotFound {
			t.Fatalf("after TTL = %d, want 404", w.Code)
		}
	})
}

func TestContentType(t *testing.T) {
	h := httpServer(t, mcp.Config{})
	for contentType, want := range map[string]int{
		"":                                http.StatusUnsupportedMediaType,
		"text/plain":                      http.StatusUnsupportedMediaType,
		"application/json; charset=utf-8": http.StatusOK,
		"application/vnd.example+json":    http.StatusOK,
	} {
		r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("Content-Type %q = %d, want %d", contentType, w.Code, want)
		}
	}
}

func TestZeroValueServerRejected(t *testing.T) {
	if err := boot.New(core.App{}, &mcp.Server{}).Build(); err == nil {
		t.Fatal("Build accepted a zero-value MCP server")
	}
}

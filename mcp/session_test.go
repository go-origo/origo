package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
)

func newSessionTestServer(t *testing.T, ttl time.Duration, capLimit int) (*Server, http.Handler, *time.Time) {
	t.Helper()
	now := time.Unix(1_700_000_000, 0).UTC()
	srv := New(Config{SessionTTL: ttl, MaxSessions: capLimit})
	srv.now = func() time.Time { return now }
	app := boot.New(core.App{}, srv)
	app.MCP("ping_cmd").Command(func(context.Context, core.NoInput) (string, core.NoErrors) {
		return "ok", nil
	})
	h, err := Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	return srv, h, &now
}

func doSessionRequest(h http.Handler, method, sid, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://localhost/mcp", strings.NewReader(body))
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/json")
	}
	if sid != "" {
		r.Header.Set(sessionHeader, sid)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestSessionTTLExpirationAndSlidingRefresh(t *testing.T) {
	_, h, now := newSessionTestServer(t, 5*time.Minute, 16)
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize"}`
	pingBody := `{"jsonrpc":"2.0","id":2,"method":"ping"}`

	w := doSessionRequest(h, http.MethodPost, "", initBody)
	if w.Code != http.StatusOK {
		t.Fatalf("init = %d", w.Code)
	}
	s1 := w.Header().Get(sessionHeader)
	if s1 == "" {
		t.Fatal("missing session id")
	}

	// Touching after 3m refreshes lastUsed, keeping s1 alive for another 5m.
	*now = now.Add(3 * time.Minute)
	if w := doSessionRequest(h, http.MethodPost, s1, pingBody); w.Code != http.StatusOK {
		t.Fatalf("ping at +3m = %d, want 200", w.Code)
	}

	*now = now.Add(3 * time.Minute)
	if w := doSessionRequest(h, http.MethodPost, s1, pingBody); w.Code != http.StatusOK {
		t.Fatalf("ping at +6m (3m idle) = %d, want 200", w.Code)
	}

	*now = now.Add(5 * time.Minute)
	if w := doSessionRequest(h, http.MethodPost, s1, pingBody); w.Code != http.StatusNotFound {
		t.Fatalf("ping after TTL = %d, want 404", w.Code)
	}

	s2 := doSessionRequest(h, http.MethodPost, "", initBody).Header().Get(sessionHeader)
	*now = now.Add(5 * time.Minute)
	if w := doSessionRequest(h, http.MethodDelete, s2, ""); w.Code != http.StatusNotFound {
		t.Fatalf("DELETE expired session = %d, want 404", w.Code)
	}
}

// A flood of initialize requests must never cost a live session, whether it comes
// from one address or from many.
func TestSessionFloodKeepsLiveSessions(t *testing.T) {
	srv, h, now := newSessionTestServer(t, 30*time.Minute, 4)
	srv.cfg.MaxSessionsPerClient = 2
	srv.now = func() time.Time {
		if srv.mu.TryLock() {
			srv.mu.Unlock()
			t.Error("the session clock ran outside the LRU lock")
		}
		return *now
	}
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize"}`
	pingBody := `{"jsonrpc":"2.0","id":2,"method":"ping"}`
	initialize := func(remote string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(initBody))
		r.Header.Set("Content-Type", "application/json")
		r.RemoteAddr = remote
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	issued := func(remote string) string {
		t.Helper()
		w := initialize(remote)
		if w.Code != http.StatusOK || w.Header().Get(sessionHeader) == "" {
			t.Fatalf("initialize from %s = %d (%s)", remote, w.Code, w.Body)
		}
		return w.Header().Get(sessionHeader)
	}
	refused := func(remote string, status int) {
		t.Helper()
		w := initialize(remote)
		if w.Code != status || w.Header().Get(sessionHeader) != "" || w.Header().Get("Retry-After") == "" {
			t.Fatalf("initialize from %s = %d %v, want %d without a session", remote, w.Code, w.Header(), status)
		}
	}

	victim := issued("192.0.2.1:1000")
	flood := issued("198.51.100.1:1")
	issued("198.51.100.1:2")
	for range 10 {
		refused("198.51.100.1:3", http.StatusTooManyRequests)
	}
	issued("[2001:db8::1]:1")
	refused("203.0.113.9:1", http.StatusServiceUnavailable)
	if w := doSessionRequest(h, http.MethodPost, victim, pingBody); w.Code != http.StatusOK {
		t.Fatalf("victim after the flood = %d, want 200", w.Code)
	}

	// A closed session frees its place, for its client too.
	if w := doSessionRequest(h, http.MethodDelete, flood, ""); w.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d", w.Code)
	}
	issued("198.51.100.1:4")

	// So do expired ones.
	*now = now.Add(30 * time.Minute)
	issued("198.51.100.1:5")
	issued("198.51.100.1:6")
	if len(srv.perClient) != 1 || len(srv.sessions) != 2 {
		t.Fatalf("%d clients and %d sessions after expiry, want 1 and 2", len(srv.perClient), len(srv.sessions))
	}
}

func TestClientKey(t *testing.T) {
	for remote, want := range map[string]string{
		"192.0.2.1:80":           "192.0.2.1/32",
		"192.0.2.1":              "192.0.2.1/32",
		"[::ffff:192.0.2.1]:80":  "192.0.2.1/32",
		"[2001:db8::1]:80":       "2001:db8::/64",
		"[2001:db8::ffff:2]:443": "2001:db8::/64",
		"[fe80::1%eth0]:80":      "fe80::/64",
		"@":                      "@",
	} {
		if got := clientKey(remote); got != want {
			t.Errorf("clientKey(%q) = %q, want %q", remote, got, want)
		}
	}
}

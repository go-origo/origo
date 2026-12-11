package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

func newSessionTestServer(t *testing.T, ttl time.Duration, capLimit int) (*Server, http.Handler, *time.Time) {
	t.Helper()
	now := time.Unix(1_700_000_000, 0).UTC()
	srv := New(Config{SessionTTL: ttl})
	srv.maxSessions = capLimit
	srv.now = func() time.Time { return now }
	app := core.New(channel.Key{}, core.App{}, srv)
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

func TestSessionLRUEvictionAtCap(t *testing.T) {
	srv, h, now := newSessionTestServer(t, 30*time.Minute, 3)
	srv.now = func() time.Time {
		if srv.mu.TryLock() {
			srv.mu.Unlock()
			t.Error("the session clock ran outside the LRU lock")
		}
		return *now
	}
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize"}`
	pingBody := `{"jsonrpc":"2.0","id":2,"method":"ping"}`

	init := func() string {
		*now = now.Add(time.Second)
		w := doSessionRequest(h, http.MethodPost, "", initBody)
		if w.Code != http.StatusOK {
			t.Fatalf("initialize = %d (%s)", w.Code, w.Body)
		}
		return w.Header().Get(sessionHeader)
	}

	s1, s2, s3 := init(), init(), init()
	// Touch s1 so s2 becomes the least recently used session.
	*now = now.Add(time.Second)
	if w := doSessionRequest(h, http.MethodPost, s1, pingBody); w.Code != http.StatusOK {
		t.Fatalf("ping s1 = %d", w.Code)
	}

	s4 := init()
	if w := doSessionRequest(h, http.MethodPost, s2, pingBody); w.Code != http.StatusNotFound {
		t.Fatalf("evicted s2 status = %d, want 404", w.Code)
	}
	for name, sid := range map[string]string{"s1": s1, "s3": s3, "s4": s4} {
		if w := doSessionRequest(h, http.MethodPost, sid, pingBody); w.Code != http.StatusOK {
			t.Fatalf("active %s status = %d, want 200", name, w.Code)
		}
	}
}

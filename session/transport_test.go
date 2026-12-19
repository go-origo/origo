package session_test

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/session"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

// serve runs an app on a real HTTP server, whose connections can be hijacked.
func serve(t *testing.T, cfg *web.Config, routes func(*core.App)) *httptest.Server {
	t.Helper()
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(nil), Config: origo.Config{HTTP: cfg, WS: &ws.Config{}}, Routes: routes,
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func request(t *testing.T, method, url, cookie string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	return res
}

func TestWebSocketReadsTheHandshakeSession(t *testing.T) {
	quiet(t)
	srv := serve(t, &web.Config{}, func(a *core.App) {
		a.HTTP("POST /login").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			if err := session.SetUser(ctx, "7"); err != nil {
				t.Error(err)
			}
			return core.NoOutput{}, nil
		})
		a.WS("me").Command(func(ctx context.Context, _ core.NoInput) (out, core.NoErrors) {
			session.Put(ctx, "x", 1)
			if err := session.Regenerate(ctx); !errors.Is(err, session.ErrReadOnly) || session.Has(ctx, "x") {
				t.Errorf("Regenerate = %v", err)
			}
			return out{session.UserID(ctx)}, nil
		})
	})
	login := request(t, http.MethodPost, srv.URL+"/login", "")
	cookie, _, _ := strings.Cut(login.Header.Get("Set-Cookie"), ";")

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/ws", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"Cookie": cookie, "Connection": "Upgrade", "Upgrade": "websocket",
		"Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "AAAAAAAAAAAAAAAAAAAAAA==",
	} {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake = %s", res.Status)
	}
	conn := res.Body.(io.ReadWriteCloser)
	defer func() { _ = conn.Close() }()
	// A masked text frame (RFC 6455) with a zero mask, then the reply's.
	msg := `{"id":1,"method":"me"}`
	if _, err := conn.Write(append([]byte{0x81, 0x80 | byte(len(msg)), 0, 0, 0, 0}, msg...)); err != nil {
		t.Fatal(err)
	}
	var head [2]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, binary.BigEndian.Uint16([]byte{0, head[1]}))
	if _, err := io.ReadFull(conn, reply); err != nil || !strings.Contains(string(reply), `"V":"7"`) {
		t.Errorf("reply = %s, %v", reply, err)
	}
}

// A stream sends the cookie with its first item and flushes every one; later changes
// are refused. Outer middleware still sees the route's pattern.
func TestStream(t *testing.T) {
	quiet(t)
	release := make(chan struct{})
	pattern := make(chan string, 1)
	logPattern := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r)
			pattern <- r.Pattern
		})
	}
	srv := serve(t, &web.Config{Middleware: []func(http.Handler) http.Handler{logPattern}}, func(a *core.App) {
		a.HTTP("GET /items").Stream(func(ctx context.Context, _ core.NoInput, s *core.Stream[int]) core.NoErrors {
			session.Put(ctx, "x", 1)
			if err := s.Send(1); err != nil {
				t.Error(err)
			}
			if err := session.Regenerate(ctx); !errors.Is(err, session.ErrCommitted) {
				t.Errorf("Regenerate = %v", err)
			}
			<-release
			return nil
		})
	})
	res := request(t, http.MethodGet, srv.URL+"/items", "")
	if !strings.HasPrefix(res.Header.Get("Set-Cookie"), "origo_session=") {
		t.Errorf("headers = %v", res.Header)
	}
	if line, err := bufio.NewReader(res.Body).ReadString('\n'); line != "event: item\n" {
		t.Errorf("first line = %q, %v", line, err)
	}
	close(release)
	select {
	case p := <-pattern:
		if p != "GET /items" {
			t.Errorf("Pattern = %q", p)
		}
	case <-time.After(5 * time.Second):
		t.Error("the stream did not end")
	}
}

// Mounted handlers that use the ResponseWriter directly keep working.
func TestMountedHandler(t *testing.T) {
	srv := serve(t, &web.Config{Mounts: []web.Mount{{Path: "/raw", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session.Put(r.Context(), "x", 1)
		w.WriteHeader(http.StatusEarlyHints)
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, "ok")
	})}}}, nil)
	res := request(t, http.MethodGet, srv.URL+"/raw", "")
	body, err := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK || string(body) != "ok" || err != nil || res.Header.Get("Set-Cookie") == "" {
		t.Errorf("GET /raw = %s %q %v %v", res.Status, body, err, res.Header)
	}
}

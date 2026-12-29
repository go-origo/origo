package session_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/session"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

// serve runs an app on a real HTTP server, whose connections can be hijacked.
func serve(t *testing.T, cfg *web.Config, routes func(*core.App)) *httptest.Server {
	t.Helper()
	return serveWith(t, origo.NewEnv(nil), nil, cfg, &ws.Config{}, routes)
}

func serveWith(t *testing.T, env *origo.Env, clock func() time.Time, cfg *web.Config, wsCfg *ws.Config, routes func(*core.App)) *httptest.Server {
	t.Helper()
	app, err := origo.New(origo.Options[core.App]{
		Env: env, Config: origo.Config{Channels: []core.Channel{web.New(*cfg), ws.New(*wsCfg)}, Clock: clock}, Register: routes,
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
	conn := dialWS(t, srv, cookie)
	if reply := wsCall(t, conn, `{"id":1,"method":"me"}`); !strings.Contains(reply, `"V":"7"`) {
		t.Errorf("reply = %s", reply)
	}
}

func dialWS(t *testing.T, srv *httptest.Server, cookie string) io.ReadWriteCloser {
	t.Helper()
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
	conn, ok := res.Body.(io.ReadWriteCloser)
	if !ok {
		t.Fatalf("upgrade body is %T", res.Body)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// wsCall sends msg and reads the reply.
func wsCall(t *testing.T, conn io.ReadWriteCloser, msg string) string {
	t.Helper()
	wsSend(t, conn, msg)
	return wsRead(t, conn)
}

// wsSend sends a masked text frame (RFC 6455, zero mask) of at most 125 bytes.
func wsSend(t *testing.T, conn io.ReadWriteCloser, msg string) {
	t.Helper()
	if _, err := conn.Write(append([]byte{0x81, 0x80 | byte(len(msg)), 0, 0, 0, 0}, msg...)); err != nil {
		t.Fatal(err)
	}
}

func wsRead(t *testing.T, conn io.ReadWriteCloser) string {
	t.Helper()
	var head [2]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		t.Fatal(err)
	}
	n := int(head[1] & 0x7f)
	switch n {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(conn, ext[:]); err != nil {
			t.Fatal(err)
		}
		n = int(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(conn, ext[:]); err != nil {
			t.Fatal(err)
		}
		n = int(binary.BigEndian.Uint64(ext[:]))
	}
	reply := make([]byte, n)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatal(err)
	}
	return string(reply)
}

func TestWebSocketSessionRevokedByLogout(t *testing.T) {
	quiet(t)
	srv := serve(t, &web.Config{}, func(a *core.App) {
		a.HTTP("POST /login").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			if err := session.SetUser(ctx, "7"); err != nil {
				t.Error(err)
			}
			return core.NoOutput{}, nil
		})
		a.HTTP("POST /logout").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			if err := session.Invalidate(ctx); err != nil {
				t.Error(err)
			}
			return core.NoOutput{}, nil
		})
		a.WS("me").Command(func(ctx context.Context, _ core.NoInput) (out, core.NoErrors) {
			return out{session.UserID(ctx)}, nil
		})
	})
	login := request(t, http.MethodPost, srv.URL+"/login", "")
	cookie, _, _ := strings.Cut(login.Header.Get("Set-Cookie"), ";")
	if cookie == "" {
		t.Fatal("no session cookie")
	}
	conn := dialWS(t, srv, cookie)
	if reply := wsCall(t, conn, `{"id":1,"method":"me"}`); !strings.Contains(reply, `"V":"7"`) {
		t.Fatalf("before logout reply = %s", reply)
	}
	if res := request(t, http.MethodPost, srv.URL+"/logout", cookie); res.StatusCode != http.StatusNoContent {
		t.Fatalf("logout = %s", res.Status)
	}
	expectRevoked(t, conn)
}

// expectRevoked reads until the connection closes, with code 1008. Only the last reply of
// a canceled call may come before, never an event.
func expectRevoked(t *testing.T, conn io.ReadWriteCloser) {
	t.Helper()
	b, err := io.ReadAll(conn)
	if err != nil || !bytes.HasSuffix(b, []byte("\x03\xf0connection revoked")) || bytes.Contains(b, []byte("secret")) {
		t.Fatalf("read %q, %v, want a close frame with code 1008", b, err)
	}
}

func TestWebSocketSessionExpires(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"memory": {"SESSION_LIFETIME": "1h", "SESSION_ABSOLUTE_LIFETIME": "2h"},
		"cookie": {"SESSION_DRIVER": "cookie", "SESSION_KEY": key1, "SESSION_LIFETIME": "1h", "SESSION_ABSOLUTE_LIFETIME": "2h"},
	} {
		t.Run(name, func(t *testing.T) {
			clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
			checks := make(chan struct{}, 2) // of the handshake, then of the connection
			wsCfg := &ws.Config{ConnectionKeys: func(context.Context) []string { checks <- struct{}{}; return nil }}
			srv := serveWith(t, origo.NewEnv(env), clock.Now, &web.Config{}, wsCfg, func(a *core.App) {
				a.HTTP("POST /login").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
					if err := session.SetUser(ctx, "7"); err != nil {
						t.Error(err)
					}
					return core.NoOutput{}, nil
				})
				a.WS("me").Command(func(ctx context.Context, _ core.NoInput) (out, core.NoErrors) {
					return out{session.UserID(ctx)}, nil
				})
			})
			login := request(t, http.MethodPost, srv.URL+"/login", "")
			cookie, _, _ := strings.Cut(login.Header.Get("Set-Cookie"), ";")
			if cookie == "" {
				t.Fatal("no session cookie")
			}
			conn := dialWS(t, srv, cookie)
			if reply := wsCall(t, conn, `{"id":1,"method":"me"}`); !strings.Contains(reply, `"V":"7"`) {
				t.Fatalf("before expiry reply = %s", reply)
			}
			<-checks
			<-checks // one that came after the expiry would close the connection
			clock.Travel(2 * time.Hour)
			if reply := wsCall(t, conn, `{"id":2,"method":"me"}`); !strings.Contains(reply, `"V":""`) {
				t.Fatalf("after expiry reply = %s", reply)
			}
		})
	}
}

// lockedLog is a log the test reads while the server may still write to it.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func captureLog(t *testing.T) *lockedLog {
	t.Helper()
	quiet(t) // restores the logger
	l := &lockedLog{}
	slog.SetDefault(slog.New(slog.NewTextHandler(l, nil)))
	return l
}

// hookStore counts reads, and runs the hook in place of one.
type hookStore struct {
	*fakeStore
	mu    sync.Mutex // the race detector does not see the order of the requests
	reads atomic.Int32
	hook  atomic.Pointer[func(context.Context) error]
}

func (h *hookStore) Read(ctx context.Context, id string) ([]byte, bool, error) {
	defer h.reads.Add(1) // when done: loggedIn returns after the connection's own reads
	if f := h.hook.Load(); f != nil {
		if err := (*f)(ctx); err != nil {
			return nil, false, err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.fakeStore.Read(ctx, id)
}

func (h *hookStore) Create(ctx context.Context, id string, r session.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.fakeStore.Create(ctx, id, r)
}

func (h *hookStore) Delete(ctx context.Context, id string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.fakeStore.Delete(ctx, id)
}

// clear removes every session without a logout, as an admin does in the database.
func (h *hookStore) clear() {
	h.mu.Lock()
	defer h.mu.Unlock()
	clear(h.records)
}

func (h *hookStore) onRead(f func(context.Context) error) { h.hook.Store(&f) }

func failRead(context.Context) error { return errFailed }

var userEvent = core.Event[string]("user.changed")

// loggedIn serves an app on a hookStore, logs user 7 in and opens a WebSocket.
func loggedIn(t *testing.T, routes func(*core.App)) (*hookStore, *httptest.Server, string, io.ReadWriteCloser) {
	t.Helper()
	h := &hookStore{fakeStore: &fakeStore{records: map[string]session.Record{}}}
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(nil), Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), ws.New(ws.Config{})}, Broker: core.NewMemoryBroker()},
		Configure: func(c *origo.Config, _ *origo.Env) { origo.Section[session.Config](c).Store = h },
		Register: func(a *core.App) {
			a.HTTP("POST /login").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				if err := session.SetUser(ctx, "7"); err != nil {
					t.Error(err)
				}
				return core.NoOutput{}, nil
			})
			a.HTTP("POST /logout").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				if err := session.Invalidate(ctx); err != nil {
					t.Error(err)
				}
				return core.NoOutput{}, nil
			})
			a.WS("me").Command(func(ctx context.Context, _ core.NoInput) (out, core.NoErrors) {
				return out{session.UserID(ctx)}, nil
			})
			routes(a)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	login := request(t, http.MethodPost, srv.URL+"/login", "")
	cookie, _, _ := strings.Cut(login.Header.Get("Set-Cookie"), ";")
	if cookie == "" {
		t.Fatal("no session cookie")
	}
	conn := dialWS(t, srv, cookie)
	// The handshake reads the store, and so do the connection's own first check and the
	// one after the subscription to the closes of other instances.
	for deadline := time.Now().Add(5 * time.Second); h.reads.Load() < 3; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the connection never checked its session")
		}
	}
	return h, srv, cookie, conn
}

func expectUser(t *testing.T, conn io.ReadWriteCloser, method, user string) {
	t.Helper()
	if reply := wsCall(t, conn, `{"id":1,"method":"`+method+`"}`); !strings.Contains(reply, `"V":"`+user+`"`) {
		t.Errorf("%s = %s, want user %q", method, reply, user)
	}
}

func TestWebSocketReadsTheStoreOncePerCall(t *testing.T) {
	quiet(t)
	store, _, _, conn := loggedIn(t, func(a *core.App) {
		a.WS("often").Command(func(ctx context.Context, _ core.NoInput) (out, core.NoErrors) {
			session.HasSession(ctx)
			session.Has(ctx, "x")
			session.ID(ctx)
			session.UserID(ctx)
			return out{session.UserID(ctx)}, nil
		})
		a.WS("items").Stream(func(ctx context.Context, _ core.NoInput, s *core.Stream[out]) core.NoErrors {
			for range 3 {
				if err := s.Send(out{session.UserID(ctx)}); err != nil {
					t.Error(err)
				}
			}
			return nil
		})
	})
	items := func(user string) {
		t.Helper()
		wsSend(t, conn, `{"id":2,"method":"items"}`)
		for range 3 {
			if reply := wsRead(t, conn); !strings.Contains(reply, `"V":"`+user+`"`) {
				t.Errorf("item = %s, want user %q", reply, user)
			}
		}
		wsRead(t, conn)
	}
	reads := func(want int32, f func()) {
		t.Helper()
		before := store.reads.Load()
		f()
		if n := store.reads.Load() - before; n != want {
			t.Errorf("reads = %d, want %d", n, want)
		}
	}
	reads(1, func() { expectUser(t, conn, "often", "7") })
	reads(1, func() { items("7") })
	store.clear()
	items("")
	expectUser(t, conn, "often", "")
}

// A failed store read hides the session from that call, not from the connection.
func TestWebSocketSurvivesAFailedRead(t *testing.T) {
	log := captureLog(t)
	store, _, _, conn := loggedIn(t, func(a *core.App) {
		a.WS("change").Command(func(ctx context.Context, _ core.NoInput) (out, core.NoErrors) {
			for _, err := range []error{session.SetUser(ctx, "8"), session.Regenerate(ctx), session.Invalidate(ctx)} {
				if !errors.Is(err, session.ErrNoSession) {
					t.Errorf("change = %v", err)
				}
			}
			return out{session.UserID(ctx)}, nil
		})
	})
	expectUser(t, conn, "me", "7")
	store.onRead(failRead)
	expectUser(t, conn, "me", "")
	expectUser(t, conn, "change", "")
	if !strings.Contains(log.String(), "checking a WebSocket session") {
		t.Errorf("log = %s", log.String())
	}
	store.onRead(func(context.Context) error { panic("store") })
	expectUser(t, conn, "me", "")
	store.onRead(func(context.Context) error { return nil })
	expectUser(t, conn, "me", "7")
}

// userLogger reads the session for each record, as an app's handler that adds the
// user to its logs does.
type userLogger struct {
	slog.Handler
	depth *atomic.Int32
}

func (u userLogger) Handle(ctx context.Context, r slog.Record) error {
	defer u.depth.Add(-1)
	if u.depth.Add(1) > 5 { // fail instead of overflowing the stack
		return errFailed
	}
	r.AddAttrs(slog.String("user", session.UserID(ctx)))
	return u.Handler.Handle(ctx, r)
}

func TestWebSocketFailedReadWithALoggerThatReadsTheSession(t *testing.T) {
	log := captureLog(t)
	store, _, _, conn := loggedIn(t, func(*core.App) {})
	var depth atomic.Int32
	slog.SetDefault(slog.New(userLogger{slog.Default().Handler(), &depth}))
	store.onRead(failRead)
	before := store.reads.Load()
	expectUser(t, conn, "me", "")
	if n := store.reads.Load() - before; n != 1 {
		t.Errorf("reads = %d, want 1", n)
	}
	if !strings.Contains(log.String(), "checking a WebSocket session") {
		t.Errorf("log = %s", log.String())
	}
}

func TestWebSocketStoreReadIsBounded(t *testing.T) {
	log := captureLog(t)
	store, _, _, conn := loggedIn(t, func(*core.App) {})
	started := make(chan struct{}, 1)
	store.onRead(func(ctx context.Context) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("the read has no deadline")
		} else if session.HasSession(ctx) {
			t.Error("the read's ctx has the session")
		}
		started <- struct{}{}
		select { // blocked until the client cancels the call
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
			return errors.New("not canceled")
		}
	})
	wsSend(t, conn, `{"id":1,"method":"me"}`)
	<-started
	wsSend(t, conn, `{"id":2,"method":"$cancel","input":{"id":1}}`)
	wsRead(t, conn)
	wsRead(t, conn)
	if got := log.String(); got != "" {
		t.Errorf("a canceled call logged %s", got)
	}
	store.onRead(func(context.Context) error { return nil })
	expectUser(t, conn, "me", "7")
}

func TestWebSocketSubscriptionAuthorizationChecksTheSession(t *testing.T) {
	quiet(t)
	users := make(chan string, 1)
	store, _, _, conn := loggedIn(t, func(a *core.App) {
		a.WS("user.changed").Subscribe(userEvent, func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			users <- session.UserID(ctx)
			return core.NoOutput{}, nil
		})
	})
	subscribe := func(user string) {
		t.Helper()
		before := store.reads.Load()
		wsCall(t, conn, `{"id":1,"method":"$subscribe","input":{"topic":"user.changed"}}`)
		if got := <-users; got != user {
			t.Errorf("authorizer's user = %q, want %q", got, user)
		}
		if n := store.reads.Load() - before; n != 1 {
			t.Errorf("reads = %d, want 1", n)
		}
	}
	subscribe("7")
	store.onRead(failRead)
	subscribe("")
	store.onRead(func(context.Context) error { return nil })
	subscribe("7")
	store.clear()
	subscribe("")
}

// A logout ends what is already running on the connection, and only on its session's.
func TestLogoutClosesSubscriptionsAndStreams(t *testing.T) {
	quiet(t)
	canceled := make(chan struct{})
	_, srv, cookie, conn := loggedIn(t, func(a *core.App) {
		a.WS("user.changed").Subscribe(userEvent, func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
		a.WS("forever").Stream(func(ctx context.Context, _ core.NoInput, s *core.Stream[out]) core.NoErrors {
			if err := s.Send(out{"first"}); err != nil {
				t.Error(err)
			}
			<-ctx.Done()
			close(canceled)
			return nil
		})
		a.HTTP("POST /change").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			if err := userEvent.Dispatch(ctx, "secret"); err != nil {
				t.Error(err)
			}
			return core.NoOutput{}, nil
		})
	})
	other, _, _ := strings.Cut(request(t, http.MethodPost, srv.URL+"/login", "").Header.Get("Set-Cookie"), ";")
	device := dialWS(t, srv, other) // the same user, logged in elsewhere
	for _, c := range []io.ReadWriteCloser{conn, device} {
		wsCall(t, c, `{"id":1,"method":"$subscribe","input":{"topic":"user.changed"}}`)
	}
	wsCall(t, conn, `{"id":2,"method":"forever"}`)

	request(t, http.MethodPost, srv.URL+"/logout", cookie)
	request(t, http.MethodPost, srv.URL+"/change", "")
	expectRevoked(t, conn)
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Error("the stream was not canceled")
	}
	if got := wsRead(t, device); !strings.Contains(got, "secret") {
		t.Errorf("the other device read %s", got)
	}
	expectUser(t, device, "me", "7")
}

// A logout between the handshake's read of the session and the registration of the
// connection finds nothing to close: the connection's own first check must.
func TestLogoutDuringTheHandshake(t *testing.T) {
	quiet(t)
	var logout atomic.Pointer[func()]
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(nil),
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), ws.New(ws.Config{ConnectionKeys: func(context.Context) []string {
			if f := logout.Swap(nil); f != nil { // the session is loaded, the connection not registered
				(*f)()
			}
			return nil
		}})}},
		Register: func(a *core.App) {
			a.HTTP("POST /login").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				if err := session.SetUser(ctx, "7"); err != nil {
					t.Error(err)
				}
				return core.NoOutput{}, nil
			})
			a.HTTP("POST /logout").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				if err := session.Invalidate(ctx); err != nil {
					t.Error(err)
				}
				return core.NoOutput{}, nil
			})
		},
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
	cookie, _, _ := strings.Cut(request(t, http.MethodPost, srv.URL+"/login", "").Header.Get("Set-Cookie"), ";")
	f := func() { request(t, http.MethodPost, srv.URL+"/logout", cookie) }
	logout.Store(&f)
	expectRevoked(t, dialWS(t, srv, cookie))
}

func TestCookieDriverLogoutClosesTheConnection(t *testing.T) {
	quiet(t)
	env := origo.NewEnv(map[string]string{"SESSION_DRIVER": "cookie", "SESSION_KEY": key1})
	srv := serveWith(t, env, nil, &web.Config{}, &ws.Config{}, func(a *core.App) {
		a.HTTP("POST /login").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			if err := session.SetUser(ctx, "7"); err != nil {
				t.Error(err)
			}
			return core.NoOutput{}, nil
		})
		a.HTTP("POST /logout").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			if err := session.Invalidate(ctx); err != nil {
				t.Error(err)
			}
			return core.NoOutput{}, nil
		})
		a.WS("me").Command(func(ctx context.Context, _ core.NoInput) (out, core.NoErrors) {
			return out{session.UserID(ctx)}, nil
		})
	})
	cookie, _, _ := strings.Cut(request(t, http.MethodPost, srv.URL+"/login", "").Header.Get("Set-Cookie"), ";")
	conn := dialWS(t, srv, cookie)
	expectUser(t, conn, "me", "7") // the connection is registered by now
	request(t, http.MethodPost, srv.URL+"/logout", cookie)
	expectRevoked(t, conn)
}

// Whatever the store can do, the connections of all the user's sessions close, and
// those of other users stay.
func TestDestroySessionsClosesTheirConnections(t *testing.T) {
	quiet(t)
	for name, env := range drivers(t) {
		t.Run(name, func(t *testing.T) {
			srv := serveWith(t, origo.NewEnv(env), nil, &web.Config{}, &ws.Config{}, func(a *core.App) {
				a.HTTP("POST /login/{user}").Command(func(ctx context.Context, in struct {
					User string `json:"user"`
				}) (core.NoOutput, core.NoErrors) {
					if err := session.SetUser(ctx, in.User); err != nil {
						t.Error(err)
					}
					return core.NoOutput{}, nil
				})
				a.HTTP("POST /revoke/{user}").Command(func(ctx context.Context, in struct {
					User string `json:"user"`
				}) (core.NoOutput, core.NoErrors) {
					err := session.DestroyUserSessions(ctx, in.User)
					return core.NoOutput{}, err
				})
				a.HTTP("POST /password").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
					user := session.UserID(ctx)
					if err := errors.Join(session.SetUser(ctx, user), session.DestroyOtherSessions(ctx, user)); err != nil {
						t.Error(err)
					}
					return core.NoOutput{}, nil
				})
				a.WS("me").Command(func(ctx context.Context, _ core.NoInput) (out, core.NoErrors) {
					return out{session.UserID(ctx)}, nil
				})
			})
			connect := func(user string) (cookie string, conn io.ReadWriteCloser) {
				t.Helper()
				cookie, _, _ = strings.Cut(request(t, http.MethodPost, srv.URL+"/login/"+user, "").Header.Get("Set-Cookie"), ";")
				conn = dialWS(t, srv, cookie)
				expectUser(t, conn, "me", user) // the connection is registered by now
				return cookie, conn
			}
			cookie, laptop := connect("7")
			_, phone := connect("7")
			_, other := connect("8")
			if res := request(t, http.MethodPost, srv.URL+"/password", cookie); res.StatusCode != http.StatusNoContent {
				t.Fatalf("password = %s", res.Status)
			}
			expectRevoked(t, laptop)
			expectRevoked(t, phone)
			expectUser(t, other, "me", "8")

			_, laptop = connect("7") // a request without a session closes them too
			if res := request(t, http.MethodPost, srv.URL+"/revoke/7", ""); res.StatusCode != http.StatusNoContent {
				t.Fatalf("revoke = %s", res.Status)
			}
			expectRevoked(t, laptop)
			expectUser(t, other, "me", "8")
		})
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

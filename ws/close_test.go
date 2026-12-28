package ws

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/commit"
)

var secretEvent = core.KeyedEvent[string]("secret.sent")

type userKey struct{}

// closeApp serves an app whose connections have the X-User header as key, unless revoked
// says they lost it.
func closeApp(t *testing.T, broker core.Broker, revoked *atomic.Bool, recheck time.Duration) (*httptest.Server, *Server) {
	t.Helper()
	events, err := core.NewEvents(broker)
	if err != nil {
		t.Fatal(err)
	}
	ch := New(Config{ConnectionKeys: func(ctx context.Context) []string {
		if revoked != nil && revoked.Load() {
			return nil
		}
		user, _ := ctx.Value(userKey{}).(string)
		return []string{user, ""}
	}})
	if recheck > 0 {
		ch.recheckEvery = recheck
	}
	app := boot.NewWith(core.App{}, map[any]any{channel.CloseConnectionsKey{}: Closer(channel.Key{}, ch, broker)}, events, nil, ch)
	app.WS("close").Command(func(ctx context.Context, in struct {
		User string `json:"user"`
	}) (core.NoOutput, core.NoErrors) {
		if err := CloseConnections(ctx, in.User); err != nil {
			t.Error(err)
		}
		return core.NoOutput{}, nil
	})
	app.WS("publish").Command(func(ctx context.Context, in struct {
		User string `json:"user"`
	}) (core.NoOutput, core.NoErrors) {
		_ = secretEvent.Dispatch(ctx, in.User, "secret")
		return core.NoOutput{}, nil
	})
	app.WS("forever").Stream(foreverStream(make(chan struct{}, 10)))
	app.WS("private").Subscribe(secretEvent, func(_ context.Context, in struct {
		User string `ws:"header=X-User"`
	}) (string, core.NoErrors) {
		return in.User, nil
	})
	h, err := Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, r.Header.Get("X-User"))))
	}))
	t.Cleanup(srv.Close)
	return srv, ch
}

func dialUser(t *testing.T, srv *httptest.Server, user string) *client {
	t.Helper()
	return dialAddr(t, srv.Listener.Addr().String(), "/", http.Header{"X-User": {user}})
}

// eventually fails the test unless ok holds within 5 seconds.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

func (s *Server) subscribedToCloses() bool {
	s.watched.mu.Lock()
	defer s.watched.mu.Unlock()
	return s.watched.unsub != nil
}

func TestCloseConnections(t *testing.T) {
	broker := core.NewMemoryBroker()
	srv1, _ := closeApp(t, broker, nil, 0)
	srv2, ch2 := closeApp(t, broker, nil, 0)
	ada, bob, admin := dialUser(t, srv2, "ada"), dialUser(t, srv2, "bob"), dialUser(t, srv1, "admin")
	eventually(t, "the other instance never subscribed", ch2.subscribedToCloses)
	for _, c := range []*client{ada, bob} {
		if got := c.call(t, `{"id":1,"method":"$subscribe","input":{"topic":"private"}}`); got["error"] != nil {
			t.Fatal(got)
		}
	}
	ada.send(t, true, opText, []byte(`{"id":2,"method":"forever"}`))

	if got := admin.call(t, `{"id":1,"method":"close","input":{"user":"ada"}}`); got["error"] != nil {
		t.Fatal(got)
	}
	admin.call(t, `{"id":2,"method":"publish","input":{"user":"ada"}}`)
	admin.call(t, `{"id":3,"method":"publish","input":{"user":"bob"}}`)
	for {
		op, p := ada.read(t)
		if op == opClose {
			if len(p) < 2 || int(p[0])<<8|int(p[1]) != closePolicy {
				t.Fatalf("close payload %q", p)
			}
			break
		}
		if string(p) == string(encodePush("private", "ada", []byte(`"secret"`))) {
			t.Fatal("a private event arrived after the close")
		}
	}
	if got := bob.reply(t, opText); got["data"] != "secret" {
		t.Fatalf("another user got %v", got)
	}
	eventually(t, "the closed connection is still registered", func() bool {
		ch2.watched.mu.Lock()
		defer ch2.watched.mu.Unlock()
		return len(ch2.watched.conns) == 1
	})
}

func TestConnectionLosesItsKey(t *testing.T) {
	var revoked atomic.Bool
	srv, _ := closeApp(t, core.NewMemoryBroker(), &revoked, 5*time.Millisecond)
	c := dialUser(t, srv, "ada")
	time.Sleep(20 * time.Millisecond)
	if got := c.call(t, `{"id":1,"method":"close","input":{"user":"bob"}}`); got["error"] != nil {
		t.Fatal(got)
	}
	revoked.Store(true)
	c.expectClose(t, closePolicy)
}

// lateBroker fails its first subscription, or holds it until released.
type lateBroker struct {
	*core.MemoryBroker
	calls   atomic.Int32
	release chan struct{}
}

func (b *lateBroker) Subscribe(ctx context.Context, topic string, deliver func([]byte)) (func(), error) {
	if b.calls.Add(1) == 1 {
		if b.release == nil {
			return nil, errors.New("down")
		}
		<-b.release
	}
	return b.MemoryBroker.Subscribe(ctx, topic, deliver)
}

func TestCloseMissedWhileTheBrokerWasDown(t *testing.T) {
	// The close came before the subscription was up, so only a recheck can find it.
	var revoked atomic.Bool
	b := &lateBroker{MemoryBroker: core.NewMemoryBroker(), release: make(chan struct{})}
	srv, _ := closeApp(t, b, &revoked, 0)
	c := dialUser(t, srv, "ada")
	eventually(t, "no subscription", func() bool { return b.calls.Load() == 1 })
	c.call(t, `{"id":1,"method":"$methods"}`)
	time.Sleep(20 * time.Millisecond) // past the first check
	revoked.Store(true)
	close(b.release)
	c.expectClose(t, closePolicy)

	// A failed subscription is tried again.
	b = &lateBroker{MemoryBroker: core.NewMemoryBroker()}
	srv, ch := closeApp(t, b, nil, 5*time.Millisecond)
	dialUser(t, srv, "ada")
	eventually(t, "never subscribed again", ch.subscribedToCloses)
	ch.DrainHTTP(channel.Key{})
	if ch.subscribedToCloses() {
		t.Error("still subscribed after the drain")
	}
}

type binding struct{ run func(context.Context) error }

func (b *binding) Defer(_ context.Context, fn func(context.Context) error) error {
	b.run = fn
	return nil
}

// A connection has a key for its session and one for its user: one check covers both.
func TestRecheckAllAsksEachConnectionOnce(t *testing.T) {
	var ws watched
	w := ws.add([]string{"session:1", "user:7"}, func() {})
	w.recheck = make(chan struct{}, 2)
	ws.recheckAll()
	if n := len(w.recheck); n != 1 {
		t.Errorf("rechecks = %d, want 1", n)
	}
}

func TestCloseConnectionsNeedsAnAppAndWaitsForTheCommit(t *testing.T) {
	if CloseConnections(t.Context(), "ada") == nil {
		t.Error("no error outside an app")
	}
	var closed []string
	b := &binding{}
	app := boot.NewWith(core.App{}, map[any]any{channel.CloseConnectionsKey{}: func(_ context.Context, key string) error {
		closed = append(closed, key)
		return nil
	}}, nil, nil)
	cmd := app.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
		if err := CloseConnections(commit.With(ctx, b), "ada", "", "bob"); err != nil {
			t.Error(err)
		}
		return core.NoOutput{}, nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
	if len(closed) != 0 {
		t.Fatalf("closed %v before the commit", closed)
	}
	if err := b.run(t.Context()); err != nil || len(closed) != 2 || closed[0] != appPrefix+"ada" {
		t.Fatalf("closed %v, %v", closed, err)
	}
}

// A connection has the keys of its session, of the session's user and of the app.
func TestConnectionKeys(t *testing.T) {
	s := New(Config{ConnectionKeys: func(context.Context) []string { return []string{"", "user:7"} }})
	for _, tc := range []struct {
		sess channel.ConnectionSession
		want []string
	}{
		{channel.ConnectionSession{}, []string{"app:user:7"}},
		{channel.ConnectionSession{ID: "a"}, []string{channel.SessionConnections("a"), "app:user:7"}},
		{channel.ConnectionSession{ID: "a", User: "7"}, []string{channel.SessionConnections("a"), channel.UserConnections("7"), "app:user:7"}},
	} {
		if got := s.connectionKeys(t.Context(), tc.sess); !slices.Equal(got, tc.want) {
			t.Errorf("connectionKeys(%+v) = %q, want %q", tc.sess, got, tc.want)
		}
	}
}

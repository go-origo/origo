package postgres

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// fakeConn is a server that tests can take down: notify reaches the listeners
// connected at that moment, as NOTIFY does.
type fakeConn struct {
	mu        sync.Mutex
	listeners map[*fakeListener]bool
	fail      error // listen fails while set
	dials     atomic.Int32
	published atomic.Int32
}

type fakeListener struct {
	ch       chan string
	drop     chan struct{}
	once     sync.Once
	onNotify func(string)
}

func newFake() *fakeConn { return &fakeConn{listeners: map[*fakeListener]bool{}} }

func (f *fakeConn) notify(ctx context.Context, _, payload string) error {
	f.published.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	for l := range f.listeners {
		l.ch <- payload
	}
	return ctx.Err()
}

func (f *fakeConn) listen(_ context.Context, _ string, onNotify func(string)) (listener, error) {
	f.dials.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return nil, f.fail
	}
	l := &fakeListener{ch: make(chan string, 64), drop: make(chan struct{}), onNotify: onNotify}
	f.listeners[l] = true
	return l, nil
}

func (f *fakeConn) close() {}

// down drops every connection; with fail set, new ones fail too.
func (f *fakeConn) down(fail error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = fail
	for l := range f.listeners {
		delete(f.listeners, l)
		l.once.Do(func() { close(l.drop) })
	}
}

func (f *fakeConn) up() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = nil
}

func (f *fakeConn) connected() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.listeners) > 0
}

func (l *fakeListener) serve(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-l.drop:
			return errors.New("connection lost")
		case p := <-l.ch:
			l.onNotify(p)
		}
	}
}

func (l *fakeListener) close() {}

func fakeBroker(t *testing.T) (*Broker, *fakeConn) {
	t.Helper()
	f := newFake()
	b := newBroker(f, "events")
	t.Cleanup(func() { _ = b.Close() })
	return b, f
}

type inbox chan string

func (in inbox) deliver(data []byte) { in <- string(data) }

func (in inbox) want(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-in:
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%q was not delivered", want)
	}
}

func (in inbox) none(t *testing.T) {
	t.Helper()
	select {
	case got := <-in:
		t.Fatalf("unexpected delivery %q", got)
	case <-time.After(50 * time.Millisecond):
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestEncode(t *testing.T) {
	for _, topic := range []string{"created", "created/7", "a:b", "12:x", "é/ü"} {
		for _, data := range []string{"", `{"a":1}`, "3:abc", "ünïcode"} {
			p, err := encode(topic, []byte(data))
			if err != nil {
				t.Fatal(err)
			}
			gotTopic, gotData, ok := decode(p)
			if !ok || gotTopic != topic || gotData != data {
				t.Fatalf("decode(%q) = %q, %q, %v", p, gotTopic, gotData, ok)
			}
		}
	}
	for _, p := range []string{"", "x", "abc:", "5:ab", "-1:", "01:a", "+1:a", " 1:a"} {
		if _, _, ok := decode(p); ok {
			t.Errorf("decode(%q) accepted", p)
		}
	}
	for _, c := range []struct{ topic, data string }{{"a\x00", ""}, {"a", "x\x00"}, {"a", "\xff"}, {"\xff", ""}} {
		if _, err := encode(c.topic, []byte(c.data)); !errors.Is(err, ErrInvalidPayload) {
			t.Errorf("encode(%q, %q) = %v", c.topic, c.data, err)
		}
	}
	// "1:t" is 3 bytes of envelope.
	if _, err := encode("t", make([]byte, maxPayload-3)); errors.Is(err, ErrPayloadTooLarge) {
		t.Fatal("payload at the limit refused")
	}
	if _, err := encode("t", []byte(strings.Repeat("a", maxPayload-2))); !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("payload over the limit: %v", err)
	}
}

func TestOpenConfig(t *testing.T) {
	for _, ch := range []string{"", "  ", strings.Repeat("c", 64), "a\x00", "\xff"} {
		if _, err := Open("postgres://localhost/x", ch); err == nil {
			t.Errorf("channel %q accepted", ch)
		}
	}
	_, err := Open("postgres://user:s3cret@host:notaport/db", "events")
	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("invalid URL: %v", err)
	}
	for _, url := range []string{"sqlite:///srv/s3cret.db", "sqlite://:memory:", "SQLite://data/app.db"} {
		if _, err := Open(url, "events"); !errors.Is(err, ErrSQLite) || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("Open(%q) = %v, want ErrSQLite", url, err)
		}
	}

	// Open does not connect; Subscribe says why it is not connected, without
	// the password.
	b, err := Open("postgres://user:s3cret@127.0.0.1:1/db?connect_timeout=1", strings.Repeat("c", 63))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	waitFor(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.lastErr != nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = b.Subscribe(ctx, "t", func([]byte) {})
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "cannot connect") || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("Subscribe while down: %v", err)
	}
}

func TestSanitize(t *testing.T) {
	pgErr := &pgconn.PgError{Code: "28P01", Message: "password authentication failed"}
	if !errors.Is(sanitize(pgErr), pgErr) {
		t.Fatal("PgError not kept")
	}
	if err := sanitize(&pgconn.ConnectError{}); err.Error() != "postgres: cannot connect to the server" {
		t.Fatal(err)
	}
	if !errors.Is(sanitize(context.Canceled), context.Canceled) {
		t.Fatal("context error not kept")
	}
}

func TestBackoff(t *testing.T) {
	for f := 1; f < 20; f++ {
		if d := backoff(f); d < minBackoff/2 || d > maxBackoff {
			t.Fatalf("backoff(%d) = %v", f, d)
		}
	}
}

func TestDeliver(t *testing.T) {
	b, _ := fakeBroker(t)
	in, other := make(inbox, 4), make(inbox, 4)
	unsub, err := b.Subscribe(t.Context(), "created/7", in.deliver)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Subscribe(t.Context(), "created/8", other.deliver); err != nil {
		t.Fatal(err)
	}
	if err := b.Publish(t.Context(), "created/7", []byte(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	in.want(t, `{"a":1}`)
	other.none(t)

	unsub()
	unsub()
	_ = b.Publish(t.Context(), "created/7", []byte("x"))
	in.none(t)

	if err := b.Publish(t.Context(), "t", []byte("\x00")); !errors.Is(err, ErrInvalidPayload) {
		t.Fatal(err)
	}
	if _, err := b.Subscribe(t.Context(), "t", nil); err == nil {
		t.Fatal("nil deliver accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := b.Publish(ctx, "t", nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := b.Subscribe(ctx, "t", in.deliver); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestReconnect(t *testing.T) {
	b, f := fakeBroker(t)
	in := make(inbox, 4)
	if _, err := b.Subscribe(t.Context(), "t", in.deliver); err != nil {
		t.Fatal(err)
	}

	// While down, Subscribe waits and reports the last failure on timeout.
	f.down(&pgconn.ConnectError{})
	waitFor(t, func() bool { return f.dials.Load() >= 2 })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	late := make(inbox, 4)
	if _, err := b.Subscribe(ctx, "t", late.deliver); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "cannot connect") {
		t.Fatalf("Subscribe while down: %v", err)
	}

	waiting := make(chan error, 1)
	go func() {
		_, err := b.Subscribe(t.Context(), "t", late.deliver)
		waiting <- err
	}()
	f.up()
	if err := <-waiting; err != nil {
		t.Fatal(err)
	}
	if !f.connected() {
		t.Fatal("Subscribe returned before the connection was up")
	}
	if err := b.Publish(t.Context(), "t", []byte("back")); err != nil {
		t.Fatal(err)
	}
	in.want(t, "back")
	late.want(t, "back")
}

func TestClose(t *testing.T) {
	b, f := fakeBroker(t)
	entered, release := make(chan struct{}), make(chan struct{})
	if _, err := b.Subscribe(t.Context(), "t", func([]byte) {
		close(entered)
		<-release
	}); err != nil {
		t.Fatal(err)
	}
	_ = b.Publish(t.Context(), "t", nil)
	<-entered

	closed := make(chan struct{})
	go func() {
		_ = b.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Close returned during a delivery")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-closed
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Publish(t.Context(), "t", nil); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if _, err := b.Subscribe(t.Context(), "t", func([]byte) {}); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if f.published.Load() != 1 {
		t.Fatal("published after Close")
	}

	// Close also releases a Subscribe waiting for a connection.
	f2 := newFake()
	f2.fail = errors.New("down") // before the broker starts, or it may connect first
	b2 := newBroker(f2, "events")
	waiting := make(chan error, 1)
	go func() {
		_, err := b2.Subscribe(t.Context(), "t", func([]byte) {})
		waiting <- err
	}()
	time.Sleep(10 * time.Millisecond)
	_ = b2.Close()
	if err := <-waiting; !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}

func TestConcurrent(t *testing.T) {
	b, f := fakeBroker(t)
	var wg sync.WaitGroup
	var got atomic.Int64
	for i := range 8 {
		wg.Go(func() {
			for range 50 {
				unsub, err := b.Subscribe(t.Context(), "t", func([]byte) { got.Add(1) })
				if err != nil {
					t.Error(err)
					return
				}
				_ = b.Publish(t.Context(), "t", []byte("x"))
				if i == 0 {
					f.down(nil)
				}
				unsub()
			}
		})
	}
	wg.Wait()
	_ = b.Close()
}

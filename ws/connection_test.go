package ws

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/web"
)

func TestConcurrentCalls(t *testing.T) {
	_, c, release, _ := saturatedServer(t, 4)
	for i := 5; i <= 20; i++ {
		got := c.call(t, fmt.Sprintf(`{"id":%d,"method":"wait"}`, i))
		if got["id"] != float64(i) || got["error"].(map[string]any)["code"] != "busy" {
			t.Fatalf("excess call = %v", got)
		}
	}
	close(release)
	seen := map[float64]bool{}
	for range 4 {
		got := c.reply(t, opText)
		id := got["id"].(float64)
		if seen[id] || id < 1 || id > 4 || got["output"] != true {
			t.Fatalf("admitted call = %v", got)
		}
		seen[id] = true
	}
}

func TestControlFramesAndDrainAtSaturation(t *testing.T) {
	for _, name := range []string{"close", "EOF", "drain"} {
		t.Run(name, func(t *testing.T) {
			ch, c, release, canceled := saturatedServer(t, 1)
			if got := c.call(t, `{"id":2,"method":"wait"}`); got["error"].(map[string]any)["code"] != "busy" {
				t.Fatalf("excess call = %v", got)
			}
			c.send(t, true, opPong, nil)
			c.send(t, true, opPing, []byte("ping"))
			if op, payload := c.read(t); op != opPong || string(payload) != "ping" {
				t.Fatalf("ping reply = %d %q", op, payload)
			}

			switch name {
			case "close":
				c.send(t, true, opClose, binary.BigEndian.AppendUint16(nil, 1000))
				c.expectClose(t, 1000)
			case "EOF":
				if err := c.nc.(*net.TCPConn).CloseWrite(); err != nil {
					t.Fatal(err)
				}
				if _, err := io.Copy(io.Discard, c.br); err != nil {
					t.Fatal(err)
				}
			case "drain":
				ch.DrainHTTP(channel.Key{})
				if got := c.call(t, `{"id":3,"method":"wait"}`); got["error"].(map[string]any)["code"] != "shutting_down" {
					t.Fatalf("call during drain = %v", got)
				}
				close(release)
				if got := c.reply(t, opText); got["id"] != 1.0 || got["output"] != true {
					t.Fatalf("active call during drain = %v", got)
				}
				c.expectClose(t, closeGoingAway)
				return
			}
			select {
			case <-canceled:
			case <-time.After(5 * time.Second):
				t.Fatal("command context stayed active")
			}
		})
	}
}

func TestIdleTimeoutAndPings(t *testing.T) {
	c := dial(t, newTestServer(t, Config{IdleTimeout: 200 * time.Millisecond}), nil)
	if op, _ := c.read(t); op != opPing {
		t.Fatalf("want a server ping, got op %d", op)
	}
	c.expectClose(t, closeGoingAway)
}

func TestShutdownClosesWithGoingAway(t *testing.T) {
	ch := New(Config{})
	app := boot.New(core.App{}, ch)
	app.WS("noop").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
	h, err := Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	srv := httptest.NewUnstartedServer(h)
	srv.Config.BaseContext = func(net.Listener) context.Context { return ctx }
	srv.Start()
	defer srv.Close()
	c := dial(t, srv, nil)
	cancel()
	c.expectClose(t, closeGoingAway)
}

func TestMountedOnWeb(t *testing.T) {
	app := boot.New(core.App{}, web.New(web.Config{}), New(Config{}))
	app.WS("ping").Command(func(context.Context, core.NoInput) (struct {
		OK bool `json:"ok"`
	}, core.NoErrors) {
		return struct {
			OK bool `json:"ok"`
		}{true}, nil
	})
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	c := dial(t, srv, nil)
	if got := c.call(t, `{"id":1,"method":"ping"}`); got["output"].(map[string]any)["ok"] != true {
		t.Fatalf("got %v", got)
	}
}

// A web.Config.Middleware wraps the mounted upgrade route, so it can refuse a
// handshake before the connection is hijacked.
func TestMiddlewareRejectsHandshake(t *testing.T) {
	requireSession := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := r.Cookie("session"); err != nil {
				http.Error(w, "unauthenticated", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	app := boot.New(core.App{}, web.New(web.Config{Middleware: []func(http.Handler) http.Handler{requireSession}}), New(Config{}))
	app.WS("ping").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	})
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/ws", nil)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("handshake without session: status %d, want %d", resp.StatusCode, http.StatusUnauthorized)
	}

	c := dial(t, srv, http.Header{"Cookie": {"session=abc"}})
	if got := c.call(t, `{"id":1,"method":"ping"}`); got["id"] != 1.0 || got["error"] != nil {
		t.Fatalf("handshake with session: %v", got)
	}
}

// serveWeb runs the app's web server until the returned cancel is called.
func serveWeb(t *testing.T, cfg web.Config, register func(*core.App)) (addr string, stop func() error) {
	t.Helper()
	ready := make(chan string, 1)
	cfg.Addr, cfg.DisableStartupMessage = "127.0.0.1:0", true
	cfg.OnReady = func(a string) { ready <- a }
	app := boot.New(core.App{}, web.New(cfg), New(Config{}))
	register(app)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Exec(ctx) }()
	t.Cleanup(cancel)
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	return addr, func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("Serve did not return")
			return nil
		}
	}
}

type waitIn struct {
	MS int `json:"ms"`
}

type waitOut struct {
	Canceled bool `json:"canceled"`
}

func waitCommand(started chan<- struct{}) func(context.Context, waitIn) (waitOut, core.NoErrors) {
	return func(ctx context.Context, in waitIn) (waitOut, core.NoErrors) {
		started <- struct{}{}
		select {
		case <-time.After(time.Duration(in.MS) * time.Millisecond):
			return waitOut{}, nil
		case <-ctx.Done():
			return waitOut{Canceled: true}, nil
		}
	}
}

func TestShutdownDrainsCalls(t *testing.T) {
	started := make(chan struct{}, 1)
	addr, stop := serveWeb(t, web.Config{ShutdownTimeout: 5 * time.Second}, func(app *core.App) {
		app.WS("wait").Command(waitCommand(started))
		app.WS("noop").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
	})
	c := dialAddr(t, addr, "/ws", nil)
	idle := dialAddr(t, addr, "/ws", nil)
	c.send(t, true, opText, []byte(`{"id":1,"method":"wait","input":{"ms":400}}`))
	<-started
	stopped := make(chan error, 1)
	go func() { stopped <- stop() }()

	idle.expectClose(t, closeGoingAway) // no call running: closes at once
	c.send(t, true, opText, []byte(`{"id":2,"method":"noop"}`))
	if got := c.reply(t, opText); got["id"] != 2.0 || got["error"].(map[string]any)["code"] != "shutting_down" ||
		got["error"].(map[string]any)["category"] != "unavailable" {
		t.Fatalf("a call during drain: %v", got)
	}
	if got := c.reply(t, opText); got["id"] != 1.0 || got["output"].(map[string]any)["canceled"] != false {
		t.Fatalf("the running call: %v", got)
	}
	c.expectClose(t, closeGoingAway)
	if err := <-stopped; err != nil {
		t.Fatalf("Serve() = %v", err)
	}
}

func TestShutdownCancelsAfterTimeout(t *testing.T) {
	started := make(chan struct{}, 1)
	addr, stop := serveWeb(t, web.Config{ShutdownTimeout: 200 * time.Millisecond}, func(app *core.App) {
		app.WS("wait").Command(waitCommand(started))
	})
	c := dialAddr(t, addr, "/ws", nil)
	c.send(t, true, opText, []byte(`{"id":1,"method":"wait","input":{"ms":60000}}`))
	<-started
	begin := time.Now()
	stopped := make(chan error, 1)
	go func() { stopped <- stop() }()
	if got := c.reply(t, opText); got["output"].(map[string]any)["canceled"] != true {
		t.Fatalf("got %v", got)
	}
	if d := time.Since(begin); d < 150*time.Millisecond {
		t.Fatalf("canceled after %v, before ShutdownTimeout", d)
	}
	c.expectClose(t, closeGoingAway)
	if err := <-stopped; err != nil {
		t.Fatalf("Serve() = %v", err)
	}
}

func TestWriteFailureClosesConnection(t *testing.T) {
	server, peer := net.Pipe()
	defer server.Close()
	defer peer.Close()
	c := &conn{nc: server, writeTimeout: 10 * time.Millisecond}
	if err := c.write(opPing, nil); !isTimeout(err) {
		t.Fatalf("first write = %v, want timeout", err)
	}
	if err := c.write(opText, []byte("later")); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("second write = %v, want net.ErrClosed", err)
	}
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("peer read = %v, want EOF", err)
	}
}

func TestFragmentDeadlineAndIdlePong(t *testing.T) {
	const timeout = 250 * time.Millisecond
	srv := newTestServer(t, Config{IdleTimeout: timeout})
	c := dial(t, srv, nil)
	for range 3 {
		if op, _ := c.read(t); op != opPing {
			t.Fatalf("idle connection received opcode %d", op)
		}
		c.send(t, true, opPong, nil)
	}
	c.send(t, false, opText, []byte(`{"id":1,`))
	for i := 0; ; i++ {
		op, payload := c.read(t)
		if op == opClose {
			if len(payload) < 2 || binary.BigEndian.Uint16(payload) != closeGoingAway {
				t.Fatalf("close payload = %v", payload)
			}
			break
		}
		if op != opPing || i == 3 {
			t.Fatalf("unfinished message stayed open, opcode %d", op)
		}
		c.send(t, true, opPong, nil)
	}
}

// stoppedConn reports conn.stop instead of letting it end the read loop, so a
// test can send a message the server reads after it began to stop.
type stoppedConn struct {
	net.Conn
	stopped chan struct{}
}

func (c stoppedConn) SetReadDeadline(time.Time) error {
	select {
	case c.stopped <- struct{}{}:
	default:
	}
	return nil
}

// $unsubscribe is accepted while draining. Once the connection was already idle,
// its end must not close the idle channel again, which panicked the process.
func TestUnsubscribeWhileDraining(t *testing.T) {
	events, err := core.NewEvents(core.NewMemoryBroker())
	if err != nil {
		t.Fatal(err)
	}
	ch := New(Config{})
	app := boot.NewWithEvents(core.App{}, events, ch)
	app.WS("todo.created").Subscribe(todoCreatedEvent,
		func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
	if _, err := Handler(app); err != nil {
		t.Fatal(err)
	}

	server, peer := net.Pipe()
	defer peer.Close()
	_ = peer.SetDeadline(time.Now().Add(5 * time.Second))
	stopped := make(chan struct{}, 1)
	served := make(chan struct{})
	go func() {
		defer close(served)
		ch.serve(httptest.NewRequest(http.MethodGet, "http://localhost/ws", nil), nil, &conn{
			nc: stoppedConn{server, stopped}, br: bufio.NewReader(server),
			maxMessage: 1 << 10, writeTimeout: 5 * time.Second,
		})
	}()
	ch.DrainHTTP(channel.Key{})
	<-stopped // no call is running: idle is closed

	c := &client{nc: peer, br: bufio.NewReader(peer)}
	for id := range 2 {
		got := c.call(t, fmt.Sprintf(`{"id":%d,"method":"$unsubscribe","input":{"topic":"todo.created"}}`, id+1))
		if got["error"] != nil {
			t.Fatalf("$unsubscribe while draining: %v", got)
		}
	}
	_ = peer.Close()
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return")
	}
}

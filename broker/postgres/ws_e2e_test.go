package postgres_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"

	"github.com/jackc/pgx/v5"
)

type wsNote struct {
	Text string `json:"text"`
}
type wsForbidden struct{ core.Forbidden[wsForbidden] }

var wsUpdated = core.KeyedEvent[wsNote]("note.updated")
var wsAlert = core.Event[wsNote]("team.alert")
var wsAudit = core.Event[wsNote]("internal.audit")

func wsApp(t *testing.T, url, ch string) (*core.App, *httptest.Server) {
	t.Helper()
	b := open(t, url, ch)
	app, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Config: origo.Config{Broker: b, Channels: []core.Channel{web.New(web.Config{}), ws.New(ws.Config{IdleTimeout: ws.NoTimeout})}}, Register: func(a *core.App) {
		a.Resolver("auth", func(_ context.Context, in struct {
			Token string `ws:"header=X-Token"`
		}) (string, core.NoErrors) {
			return in.Token, nil
		})
		a.WS("note.updated").Subscribe(wsUpdated, func(_ context.Context, in struct {
			Room string `json:"room"`
			User string `ext:"auth"`
		}) (string, core.Err[wsForbidden]) {
			if (in.User != "alice" || in.Room != "7") && (in.User != "bob" || in.Room != "8") {
				return "", wsForbidden{}
			}
			return in.Room, nil
		})
		a.WS("team.alert").Subscribe(wsAlert, func(_ context.Context, in struct {
			User string `ext:"auth"`
		}) (core.NoOutput, core.Err[wsForbidden]) {
			if in.User != "admin" {
				return core.NoOutput{}, wsForbidden{}
			}
			return core.NoOutput{}, nil
		})
		a.ON(wsAudit).Command(func(context.Context, wsNote) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
	}})
	if err != nil {
		t.Fatal(err)
	}
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return app, s
}

type wsClient struct {
	conn   net.Conn
	reader *bufio.Reader
}

func wsDial(t *testing.T, s *httptest.Server, token string) *wsClient {
	t.Helper()
	c, err := net.Dial("tcp", s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	_, err = fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: MDEyMzQ1Njc4OWFiY2RlZg==\r\nX-Token: %s\r\n\r\n", token)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 101 {
		t.Fatalf("handshake: %v", resp.Status)
	}
	_ = c.SetDeadline(time.Time{})
	return &wsClient{c, br}
}
func (c *wsClient) send(t *testing.T, op byte, p []byte) {
	t.Helper()
	if len(p) >= 126 {
		t.Fatal("test frame too large")
	}
	var key [4]byte
	if _, err := rand.Read(key[:]); err != nil {
		t.Fatal(err)
	}
	frame := append([]byte{0x80 | op, 0x80 | byte(len(p))}, key[:]...)
	for i, v := range p {
		frame = append(frame, v^key[i%4])
	}
	if _, err := c.conn.Write(frame); err != nil {
		t.Fatal(err)
	}
}
func (c *wsClient) read(t *testing.T, timeout time.Duration) (map[string]any, error) {
	t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	for {
		var h [2]byte
		if _, err := io.ReadFull(c.reader, h[:]); err != nil {
			return nil, err
		}
		n := uint64(h[1] & 127)
		switch n {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(c.reader, b[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(c.reader, b[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		if n > 1<<20 {
			t.Fatal("large frame")
		}
		p := make([]byte, n)
		if _, err := io.ReadFull(c.reader, p); err != nil {
			return nil, err
		}
		switch h[0] & 15 {
		case 9:
			c.send(t, 10, p)
			continue
		case 10:
			continue
		case 1:
			var v map[string]any
			if err := json.Unmarshal(p, &v); err != nil {
				t.Fatal(err)
			}
			return v, nil
		default:
			t.Fatalf("unexpected frame %d", h[0]&15)
		}
	}
}
func (c *wsClient) sub(t *testing.T, topic, room, category string) {
	t.Helper()
	msg := fmt.Sprintf(`{"id":1,"method":"$subscribe","input":{"topic":%q,"input":{"room":%q}}}`, topic, room)
	if room == "" {
		msg = fmt.Sprintf(`{"id":1,"method":"$subscribe","input":{"topic":%q}}`, topic)
	}
	c.send(t, 1, []byte(msg))
	v, err := c.read(t, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if category == "" {
		if v["output"] == nil {
			t.Fatalf("subscribe: %v", v)
		}
		return
	}
	e, ok := v["error"].(map[string]any)
	if !ok || (e["category"] != category && e["code"] != category) {
		t.Fatalf("subscribe: %v, want %s", v, category)
	}
}
func (c *wsClient) want(t *testing.T, topic, text string) {
	t.Helper()
	v, err := c.read(t, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	data, ok := v["data"].(map[string]any)
	if !ok || v["topic"] != topic || data["text"] != text {
		t.Fatalf("push: %v", v)
	}
}
func (c *wsClient) none(t *testing.T) {
	t.Helper()
	v, err := c.read(t, 250*time.Millisecond)
	if err == nil {
		t.Fatalf("unexpected push: %v", v)
	}
	if e, ok := err.(net.Error); !ok || !e.Timeout() {
		t.Fatal(err)
	}
}
func wsContext(t *testing.T, a *core.App) context.Context {
	t.Helper()
	return core.WithEvents(t.Context(), a.Events())
}
func TestTwoInstanceWebSocketE2E(t *testing.T) {
	url, _ := dsn(t)
	ch := channel()
	_, srvA := wsApp(t, url, ch)
	b, _ := wsApp(t, url, ch)
	c, _ := wsApp(t, url, ch+"_other")
	alice, bob, admin := wsDial(t, srvA, "alice"), wsDial(t, srvA, "bob"), wsDial(t, srvA, "admin")
	alice.sub(t, "note.updated", "7", "")
	bob.sub(t, "note.updated", "8", "")
	admin.sub(t, "team.alert", "", "")
	alice.sub(t, "note.updated", "8", "forbidden")
	bob.sub(t, "note.updated", "7", "forbidden")
	alice.sub(t, "team.alert", "", "forbidden")
	bob.sub(t, "team.alert", "", "forbidden")
	admin.sub(t, "internal.audit", "", "unknown_topic")
	ctx := wsContext(t, b)
	if err := wsUpdated.Dispatch(ctx, "7", wsNote{"seven"}); err != nil {
		t.Fatal(err)
	}
	alice.want(t, "note.updated", "seven")
	bob.none(t)
	admin.none(t)
	if err := wsUpdated.Dispatch(ctx, "8", wsNote{"eight"}); err != nil {
		t.Fatal(err)
	}
	bob.want(t, "note.updated", "eight")
	alice.none(t)
	admin.none(t)
	if err := wsAlert.Dispatch(ctx, wsNote{"alert"}); err != nil {
		t.Fatal(err)
	}
	admin.want(t, "team.alert", "alert")
	alice.none(t)
	bob.none(t)
	if err := wsAudit.Dispatch(ctx, wsNote{"audit"}); err != nil {
		t.Fatal(err)
	}
	if err := wsUpdated.Dispatch(wsContext(t, c), "7", wsNote{"isolated"}); err != nil {
		t.Fatal(err)
	}
	alice.none(t)
	bob.none(t)
	admin.none(t)
}
func TestTwoInstanceWebSocketReconnect(t *testing.T) {
	url, appName := dsn(t)
	ch := channel()
	_, srvA := wsApp(t, url, ch)
	b, _ := wsApp(t, url, ch)
	alice, admin := wsDial(t, srvA, "alice"), wsDial(t, srvA, "admin")
	alice.sub(t, "note.updated", "7", "")
	admin.sub(t, "team.alert", "", "")
	ctx := wsContext(t, b)
	if err := wsUpdated.Dispatch(ctx, "7", wsNote{"before"}); err != nil {
		t.Fatal(err)
	}
	if err := wsAlert.Dispatch(ctx, wsNote{"before"}); err != nil {
		t.Fatal(err)
	}
	alice.want(t, "note.updated", "before")
	admin.want(t, "team.alert", "before")
	conn, err := pgx.Connect(t.Context(), os.Getenv("ORIGO_TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err = conn.Exec(t.Context(), "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = $1", appName); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	gotA, gotB := false, false
	for time.Now().Before(deadline) && (!gotA || !gotB) {
		if !gotA {
			_ = wsUpdated.Dispatch(ctx, "7", wsNote{"after"})
		}
		if !gotB {
			_ = wsAlert.Dispatch(ctx, wsNote{"after"})
		}
		if !gotA {
			v, e := alice.read(t, 200*time.Millisecond)
			if e == nil {
				gotA = v["topic"] == "note.updated"
			} else if n, ok := e.(net.Error); !ok || !n.Timeout() {
				t.Fatal(e)
			}
		}
		if !gotB {
			v, e := admin.read(t, 200*time.Millisecond)
			if e == nil {
				gotB = v["topic"] == "team.alert"
			} else if n, ok := e.(net.Error); !ok || !n.Timeout() {
				t.Fatal(e)
			}
		}
	}
	if !gotA || !gotB {
		t.Fatal("delivery did not recover")
	}
}

type wsTokenKey struct{}

// A process without the ws channel, such as a worker, closes the connections of a user on
// another instance.
func TestTwoInstanceCloseConnections(t *testing.T) {
	url, _ := dsn(t)
	ch := channel()
	withToken := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), wsTokenKey{}, r.Header.Get("X-Token"))))
		})
	}
	app, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Config: origo.Config{
		Broker: open(t, url, ch),
		Channels: []core.Channel{
			web.New(web.Config{Middleware: []func(http.Handler) http.Handler{withToken}}),
			ws.New(ws.Config{IdleTimeout: ws.NoTimeout, ConnectionKeys: func(ctx context.Context) []string {
				token, _ := ctx.Value(wsTokenKey{}).(string)
				return []string{token}
			}}),
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	var closeUser *core.Command[core.NoInput, core.NoOutput]
	worker, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Config: origo.Config{Broker: open(t, url, ch)}, Register: func(a *core.App) {
		closeUser = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			if err := ws.CloseConnections(ctx, "alice"); err != nil {
				t.Error(err)
			}
			return core.NoOutput{}, nil
		})
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.Build(); err != nil {
		t.Fatal(err)
	}

	alice, bob := wsDial(t, srv, "alice"), wsDial(t, srv, "bob")
	_ = alice.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	closed := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(alice.reader)
		closed <- string(b)
	}()
	for {
		if _, err := closeUser.Call(t.Context(), core.NoInput{}); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-closed:
			if !strings.HasSuffix(got, "\x03\xf0connection revoked") {
				t.Fatalf("alice read %q, want a close with code 1008", got)
			}
			bob.none(t)
			return
		case <-time.After(20 * time.Millisecond): // the instance may not be subscribed yet
		}
	}
}

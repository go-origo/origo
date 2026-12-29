package redis_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

type wsClient struct {
	conn   net.Conn
	reader *bufio.Reader
}

func dialWS(t *testing.T, srv *httptest.Server, headers http.Header) *wsClient {
	t.Helper()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	_, err = fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n", key)
	if err != nil {
		t.Fatal(err)
	}
	if err := headers.Write(c); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(c, "\r\n"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 101 {
		t.Fatalf("handshake: %s", resp.Status)
	}
	return &wsClient{c, br}
}
func (c *wsClient) frame(t *testing.T, op byte, payload []byte) {
	t.Helper()
	h := []byte{0x80 | op}
	n := len(payload)
	if n < 126 {
		h = append(h, 0x80|byte(n))
	} else {
		h = append(h, 0xfe)
		h = binary.BigEndian.AppendUint16(h, uint16(n))
	}
	var key [4]byte
	if _, err := rand.Read(key[:]); err != nil {
		t.Fatal(err)
	}
	h = append(h, key[:]...)
	for i, b := range payload {
		h = append(h, b^key[i%4])
	}
	if _, err := c.conn.Write(h); err != nil {
		t.Fatal(err)
	}
}
func (c *wsClient) send(t *testing.T, msg any) {
	t.Helper()
	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	c.frame(t, 1, b)
}
func (c *wsClient) read(timeout time.Duration) (map[string]any, error) {
	if err := c.conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	for {
		var h [2]byte
		if _, err := io.ReadFull(c.reader, h[:]); err != nil {
			return nil, err
		}
		if h[1]&0x80 != 0 {
			return nil, fmt.Errorf("masked server frame")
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
			return nil, fmt.Errorf("oversized frame")
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(c.reader, b); err != nil {
			return nil, err
		}
		switch h[0] & 15 {
		case 1:
			var v map[string]any
			err := json.Unmarshal(b, &v)
			return v, err
		case 9:
			var mask [4]byte
			if _, err := rand.Read(mask[:]); err != nil {
				return nil, err
			}
			frame := append([]byte{0x8a, 0x80 | byte(len(b))}, mask[:]...)
			for i, v := range b {
				frame = append(frame, v^mask[i%4])
			}
			if _, err := c.conn.Write(frame); err != nil {
				return nil, err
			}
			continue
		case 10:
			continue
		default:
			return nil, fmt.Errorf("unexpected frame %d", h[0]&15)
		}
	}
}
func (c *wsClient) readJSON(t *testing.T, timeout time.Duration) map[string]any {
	t.Helper()
	v, err := c.read(timeout)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
func (c *wsClient) subscribe(t *testing.T, id int, topic string, input any) map[string]any {
	t.Helper()
	c.send(t, map[string]any{"id": id, "method": "$subscribe", "input": map[string]any{"topic": topic, "input": input}})
	return c.readJSON(t, 5*time.Second)
}
func (c *wsClient) unsubscribe(t *testing.T, id int, topic, key string) map[string]any {
	t.Helper()
	c.send(t, map[string]any{"id": id, "method": "$unsubscribe", "input": map[string]any{"topic": topic, "key": key}})
	return c.readJSON(t, 5*time.Second)
}
func (c *wsClient) expectNoPush(t *testing.T, wait time.Duration) {
	t.Helper()
	v, err := c.read(wait)
	if err == nil {
		t.Fatalf("unexpected frame: %v", v)
	}
	if e, ok := err.(net.Error); !ok || !e.Timeout() {
		t.Fatal(err)
	}
}

type wsNote struct {
	Text string `json:"text"`
}
type wsDenied struct{ core.Forbidden[wsDenied] }

var wsUpdated = core.KeyedEvent[wsNote]("note.updated")
var wsAlert = core.Event[wsNote]("team.alert")
var wsAudit = core.Event[wsNote]("internal.audit")

func wsApp(t *testing.T, url, p string, listened *atomic.Int64) (*core.App, *httptest.Server) {
	t.Helper()
	broker := open(t, url, p)
	app, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Config: origo.Config{Broker: broker, Channels: []core.Channel{web.New(web.Config{}), ws.New(ws.Config{IdleTimeout: ws.NoTimeout})}}, Register: func(a *core.App) {
		a.Resolver("auth", func(_ context.Context, in struct {
			Token string `ws:"header=X-Token"`
		}) (string, core.Err[wsDenied]) {
			if in.Token == "" {
				return "", wsDenied{}
			}
			return in.Token, nil
		})
		a.WS("note.updated").Subscribe(wsUpdated, func(_ context.Context, in struct {
			Room string `json:"room"`
			User string `ext:"auth"`
		}) (string, core.Err[wsDenied]) {
			if (in.User == "alice" && in.Room == "7") || (in.User == "bob" && in.Room == "8") {
				return in.Room, nil
			}
			return "", wsDenied{}
		})
		a.WS("team.alert").Subscribe(wsAlert, func(_ context.Context, in struct {
			User string `ext:"auth"`
		}) (core.NoOutput, core.Err[wsDenied]) {
			if in.User != "admin" {
				return core.NoOutput{}, wsDenied{}
			}
			return core.NoOutput{}, nil
		})
		a.ON(wsAudit).Command(func(context.Context, wsNote) (core.NoOutput, core.NoErrors) {
			listened.Add(1)
			return core.NoOutput{}, nil
		})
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
	return app, srv
}
func checkOutput(t *testing.T, v map[string]any, topic, key string) {
	t.Helper()
	out, ok := v["output"].(map[string]any)
	if !ok || out["topic"] != topic || (key != "" && out["key"] != key) {
		t.Fatalf("bad response: %v", v)
	}
}
func checkError(t *testing.T, v map[string]any, field, want string) {
	t.Helper()
	e, ok := v["error"].(map[string]any)
	if !ok || e[field] != want {
		t.Fatalf("bad error: %v", v)
	}
}
func checkPush(t *testing.T, c *wsClient, topic, key, text string) {
	t.Helper()
	v := c.readJSON(t, 5*time.Second)
	data, ok := v["data"].(map[string]any)
	if !ok || v["topic"] != topic || (key != "" && v["key"] != key) || data["text"] != text {
		t.Fatalf("bad push: %v", v)
	}
}
func TestTwoInstanceWebSocketE2E(t *testing.T) {
	servers(t, func(t *testing.T, url string) {
		p := prefix(t)
		var a, b, c atomic.Int64
		_, srv := wsApp(t, url, p, &a)
		appB, _ := wsApp(t, url, p, &b)
		appC, _ := wsApp(t, url, p+"other:", &c)
		alice := dialWS(t, srv, http.Header{"X-Token": {"alice"}})
		bob := dialWS(t, srv, http.Header{"X-Token": {"bob"}})
		admin := dialWS(t, srv, http.Header{"X-Token": {"admin"}})
		anon := dialWS(t, srv, nil)
		checkOutput(t, alice.subscribe(t, 1, "note.updated", map[string]any{"room": "7"}), "note.updated", "7")
		checkError(t, alice.subscribe(t, 2, "note.updated", map[string]any{"room": "8"}), "category", "forbidden")
		checkError(t, anon.subscribe(t, 1, "note.updated", map[string]any{"room": "7"}), "category", "forbidden")
		checkError(t, anon.subscribe(t, 2, "team.alert", nil), "category", "forbidden")
		checkError(t, alice.subscribe(t, 3, "team.alert", nil), "category", "forbidden")
		checkOutput(t, admin.subscribe(t, 1, "team.alert", nil), "team.alert", "")
		checkError(t, admin.subscribe(t, 2, "internal.audit", nil), "code", "unknown_topic")
		checkOutput(t, bob.subscribe(t, 1, "note.updated", map[string]any{"room": "8"}), "note.updated", "8")
		ctx := core.WithEvents(t.Context(), appB.Events())
		if err := wsUpdated.Dispatch(ctx, "7", wsNote{"seven"}); err != nil {
			t.Fatal(err)
		}
		checkPush(t, alice, "note.updated", "7", "seven")
		bob.expectNoPush(t, 100*time.Millisecond)
		admin.expectNoPush(t, 100*time.Millisecond)
		if err := wsUpdated.Dispatch(ctx, "8", wsNote{"eight"}); err != nil {
			t.Fatal(err)
		}
		checkPush(t, bob, "note.updated", "8", "eight")
		alice.expectNoPush(t, 100*time.Millisecond)
		admin.expectNoPush(t, 100*time.Millisecond)
		if err := wsAlert.Dispatch(ctx, wsNote{"alert"}); err != nil {
			t.Fatal(err)
		}
		checkPush(t, admin, "team.alert", "", "alert")
		alice.expectNoPush(t, 100*time.Millisecond)
		bob.expectNoPush(t, 100*time.Millisecond)
		if err := wsAudit.Dispatch(ctx, wsNote{"audit"}); err != nil {
			t.Fatal(err)
		}
		if a.Load() != 0 || b.Load() != 1 {
			t.Fatalf("audit listeners %d %d", a.Load(), b.Load())
		}
		for _, cl := range []*wsClient{alice, bob, admin} {
			cl.expectNoPush(t, 100*time.Millisecond)
		}
		ctx = core.WithEvents(t.Context(), appC.Events())
		if err := wsUpdated.Dispatch(ctx, "7", wsNote{"other"}); err != nil {
			t.Fatal(err)
		}
		if err := wsAlert.Dispatch(ctx, wsNote{"other"}); err != nil {
			t.Fatal(err)
		}
		for _, cl := range []*wsClient{alice, bob, admin} {
			cl.expectNoPush(t, 100*time.Millisecond)
		}
	})
}

func TestTwoInstanceWebSocketBrokerRestart(t *testing.T) {
	run := func(t *testing.T, url string, unsubscribed bool, restart func(*wsClient, string)) {
		t.Helper()
		p := prefix(t)
		var a, b atomic.Int64
		_, srv := wsApp(t, url, p, &a)
		app, _ := wsApp(t, url, p, &b)
		alice := dialWS(t, srv, http.Header{"X-Token": {"alice"}})
		bob := dialWS(t, srv, http.Header{"X-Token": {"bob"}})
		admin := dialWS(t, srv, http.Header{"X-Token": {"admin"}})
		checkOutput(t, alice.subscribe(t, 1, "note.updated", map[string]any{"room": "7"}), "note.updated", "7")
		checkOutput(t, bob.subscribe(t, 1, "note.updated", map[string]any{"room": "8"}), "note.updated", "8")
		checkOutput(t, admin.subscribe(t, 1, "team.alert", nil), "team.alert", "")
		ctx := core.WithEvents(t.Context(), app.Events())
		if err := wsUpdated.Dispatch(ctx, "7", wsNote{"initial"}); err != nil {
			t.Fatal(err)
		}
		checkPush(t, alice, "note.updated", "7", "initial")
		if err := wsUpdated.Dispatch(ctx, "8", wsNote{"initial"}); err != nil {
			t.Fatal(err)
		}
		checkPush(t, bob, "note.updated", "8", "initial")
		if err := wsAlert.Dispatch(ctx, wsNote{"initial"}); err != nil {
			t.Fatal(err)
		}
		checkPush(t, admin, "team.alert", "", "initial")
		restart(bob, p)
		// Retry until both subscriptions have been restored; each attempt is consumed
		// before publishing another so that no duplicate frames remain queued.
		for _, tc := range []struct {
			client     *wsClient
			topic, key string
		}{{alice, "note.updated", "7"}, {admin, "team.alert", ""}} {
			deadline := time.Now().Add(10 * time.Second)
			for {
				var err error
				if tc.key != "" {
					err = wsUpdated.Dispatch(ctx, tc.key, wsNote{"restored"})
				} else {
					err = wsAlert.Dispatch(ctx, wsNote{"restored"})
				}
				if err != nil && time.Now().After(deadline) {
					t.Fatal(err)
				}
				v, readErr := tc.client.read(150 * time.Millisecond)
				if readErr == nil {
					data, ok := v["data"].(map[string]any)
					if !ok || v["topic"] != tc.topic || data["text"] != "restored" {
						t.Fatalf("unexpected push %v", v)
					}
					break
				}
				if e, ok := readErr.(net.Error); !ok || !e.Timeout() {
					t.Fatal(readErr)
				}
				if time.Now().After(deadline) {
					t.Fatal("reconnect timed out")
				}
			}
		}
		if err := wsUpdated.Dispatch(ctx, "8", wsNote{"gone"}); err != nil {
			t.Fatal(err)
		}
		if unsubscribed {
			bob.expectNoPush(t, 200*time.Millisecond)
		}
	}
	t.Run("miniredis", func(t *testing.T) {
		s := miniredis.RunT(t)
		run(t, "redis://"+s.Addr(), true, func(bob *wsClient, p string) {
			s.Close()
			checkOutput(t, bob.unsubscribe(t, 2, "note.updated", "8"), "note.updated", "8")
			if err := s.Restart(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if n := s.PubSubNumSub(p + "note.updated/8")[p+"note.updated/8"]; n != 0 {
					t.Errorf("unsubscribed topic restored: %d", n)
				}
			})
		})
	})
	t.Run("redis", func(t *testing.T) {
		url := os.Getenv("ORIGO_TEST_REDIS_URL")
		if url == "" {
			t.Skip("ORIGO_TEST_REDIS_URL is not set")
		}
		run(t, url, false, func(_ *wsClient, _ string) {
			opts, err := goredis.ParseURL(url)
			if err != nil {
				t.Fatal(err)
			}
			client := goredis.NewClient(opts)
			defer client.Close()
			if err := client.Do(t.Context(), "CLIENT", "KILL", "TYPE", "pubsub").Err(); err != nil {
				t.Fatal(err)
			}
		})
	})
}

type wsTokenKey struct{}

// A process without the ws channel, such as a worker, closes the connections of a user on
// another instance.
func TestTwoInstanceCloseConnections(t *testing.T) {
	servers(t, func(t *testing.T, url string) { testCloseConnections(t, url, prefix(t)) })
}

func testCloseConnections(t *testing.T, url, p string) {
	t.Helper()
	withToken := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), wsTokenKey{}, r.Header.Get("X-Token"))))
		})
	}
	app, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Config: origo.Config{
		Broker: open(t, url, p),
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
	worker, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Config: origo.Config{Broker: open(t, url, p)}, Register: func(a *core.App) {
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

	alice, bob := dialWS(t, srv, http.Header{"X-Token": {"alice"}}), dialWS(t, srv, http.Header{"X-Token": {"bob"}})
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
			bob.expectNoPush(t, 100*time.Millisecond)
			return
		case <-time.After(20 * time.Millisecond): // the instance may not be subscribed yet
		}
	}
}

package ws

import (
	"bufio"
	"bytes"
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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gowuwu/gowuwu/core"
	"github.com/gowuwu/gowuwu/web"
)

type echoIn struct {
	Text  string `json:"text" validate:"required"`
	Token string `ws:"header=X-Token"`
	Sess  string `ws:"cookie=session"`
}

type echoOut struct {
	Text  string `json:"text"`
	Token string `json:"token"`
	Sess  string `json:"sess"`
}

type gone struct {
	core.NotFound[gone]
	ID int `json:"id"`
}

func newTestServer(t *testing.T, cfg Config) *httptest.Server {
	t.Helper()
	ch := New(cfg)
	app := core.New(core.App{}, ch)
	app.WS("echo").Command(func(_ context.Context, in echoIn) (echoOut, core.NoErrors) {
		return echoOut(in), nil
	})
	app.WS("todo").Branch().WS("gone").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[gone]) {
		return core.NoOutput{}, gone{ID: 7}
	})
	app.WS("slow").Command(func(ctx context.Context, in struct {
		MS int `json:"ms"`
	}) (struct {
		MS int `json:"ms"`
	}, core.NoErrors) {
		select {
		case <-time.After(time.Duration(in.MS) * time.Millisecond):
		case <-ctx.Done():
		}
		return struct {
			MS int `json:"ms"`
		}{in.MS}, nil
	})
	h, err := Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

type client struct {
	nc net.Conn
	br *bufio.Reader
}

func dial(t *testing.T, srv *httptest.Server, hdr http.Header) *client {
	t.Helper()
	nc, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	path := "/"
	if _, direct := srv.Config.Handler.(*Server); !direct {
		path = "/ws"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "GET %s HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: keep-alive, Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n", path, key)
	for k, vs := range hdr {
		for _, v := range vs {
			fmt.Fprintf(&b, "%s: %s\r\n", k, v)
		}
	}
	b.WriteString("\r\n")
	if _, err := io.WriteString(nc, b.String()); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(nc)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Sec-WebSocket-Accept") != acceptKey(key) {
		t.Fatalf("handshake: %d %v", resp.StatusCode, resp.Header)
	}
	_ = nc.SetDeadline(time.Now().Add(5 * time.Second))
	return &client{nc, br}
}

func (c *client) send(t *testing.T, fin bool, op byte, payload []byte) {
	t.Helper()
	first := op
	if fin {
		first |= 0x80
	}
	h := []byte{first}
	switch l := len(payload); {
	case l < 126:
		h = append(h, 0x80|byte(l))
	case l <= 0xFFFF:
		h = append(h, 0x80|126)
		h = binary.BigEndian.AppendUint16(h, uint16(l))
	default:
		h = append(h, 0x80|127)
		h = binary.BigEndian.AppendUint64(h, uint64(l))
	}
	var key [4]byte
	_, _ = rand.Read(key[:])
	h = append(h, key[:]...)
	masked := bytes.Clone(payload)
	for i := range masked {
		masked[i] ^= key[i&3]
	}
	if _, err := c.nc.Write(append(h, masked...)); err != nil {
		t.Fatal(err)
	}
}

func (c *client) read(t *testing.T) (byte, []byte) {
	t.Helper()
	var h [2]byte
	if _, err := io.ReadFull(c.br, h[:]); err != nil {
		t.Fatal(err)
	}
	if h[1]&0x80 != 0 {
		t.Fatal("server frames must not be masked")
	}
	n := uint64(h[1] & 0x7F)
	switch n {
	case 126:
		var l [2]byte
		_, _ = io.ReadFull(c.br, l[:])
		n = uint64(binary.BigEndian.Uint16(l[:]))
	case 127:
		var l [8]byte
		_, _ = io.ReadFull(c.br, l[:])
		n = binary.BigEndian.Uint64(l[:])
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(c.br, p); err != nil {
		t.Fatal(err)
	}
	return h[0] & 0x0F, p
}

func (c *client) call(t *testing.T, msg string) map[string]any {
	t.Helper()
	c.send(t, true, opText, []byte(msg))
	for {
		op, p := c.read(t)
		if op == opPing {
			continue
		}
		if op != opText {
			t.Fatalf("op %d: %q", op, p)
		}
		var out map[string]any
		if err := json.Unmarshal(p, &out); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		return out
	}
}

func (c *client) expectClose(t *testing.T, code uint16) {
	t.Helper()
	for {
		op, p := c.read(t)
		if op != opClose {
			continue
		}
		if len(p) < 2 || binary.BigEndian.Uint16(p) != code {
			t.Fatalf("close payload %q, want code %d", p, code)
		}
		return
	}
}

func TestCalls(t *testing.T) {
	srv := newTestServer(t, Config{})
	c := dial(t, srv, http.Header{"X-Token": {"abc"}, "Cookie": {"session=s1"}})
	for _, tc := range []struct {
		name, msg, want string
	}{
		{"success with header and cookie", `{"id":1,"method":"echo","input":{"text":"hi"}}`, `{"id":1,"output":{"sess":"s1","text":"hi","token":"abc"}}`},
		{"string id", `{"id":"a","method":"echo","input":{"text":"x"}}`, `{"id":"a","output":{"sess":"s1","text":"x","token":"abc"}}`},
		{"validation", `{"id":2,"method":"echo","input":{}}`, `{"error":{"category":"invalid","code":"invalid_input","errors":[{"field":"text","message":"is required"}],"message":"the input is not valid"},"id":2}`},
		{"unknown field", `{"id":3,"method":"echo","input":{"text":"x","nope":1}}`, `"category":"invalid"`},
		{"typed failure with data", `{"id":4,"method":"todo.gone"}`, `{"error":{"category":"not_found","code":"gone","data":{"id":7},"message":"gone"},"id":4}`},
		{"unknown method", `{"id":5,"method":"nope"}`, `{"error":{"category":"not_found","code":"unknown_method","message":"unknown method"},"id":5}`},
		{"bad json", `{`, `"code":"bad_request"`},
		{"object id", `{"id":{},"method":"echo"}`, `"code":"bad_request"`},
		{"no method", `{"id":6}`, `{"error":{"category":"invalid","code":"bad_request"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := json.Marshal(c.call(t, tc.msg), json.Deterministic(true))
			if !strings.Contains(string(got), strings.TrimSuffix(tc.want, "}")) && string(got) != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestFragmentsAndPing(t *testing.T) {
	c := dial(t, newTestServer(t, Config{}), nil)
	c.send(t, true, opPing, []byte("p"))
	if op, p := c.read(t); op != opPong || string(p) != "p" {
		t.Fatalf("pong: %d %q", op, p)
	}
	c.send(t, false, opText, []byte(`{"id":1,"method":"ec`))
	c.send(t, true, opPing, nil) // control frames may interleave fragments
	if op, _ := c.read(t); op != opPong {
		t.Fatal("want pong between fragments")
	}
	c.send(t, true, opContinuation, []byte(`ho","input":{"text":"frag"}}`))
	if op, p := c.read(t); op != opText || !strings.Contains(string(p), `"frag"`) {
		t.Fatalf("fragmented call: %q", p)
	}
	c.send(t, true, opClose, binary.BigEndian.AppendUint16(nil, 1000))
	c.expectClose(t, 1000)
}

func TestProtocolErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		do   func(*client, *testing.T)
		code uint16
	}{
		{"binary", func(c *client, t *testing.T) { c.send(t, true, opBinary, []byte{1}) }, closeUnsupported},
		{"too big", func(c *client, t *testing.T) { c.send(t, true, opText, bytes.Repeat([]byte("a"), 2048)) }, closeTooBig},
		{"too big across fragments", func(c *client, t *testing.T) {
			c.send(t, false, opText, bytes.Repeat([]byte("a"), 1000))
			c.send(t, true, opContinuation, bytes.Repeat([]byte("a"), 1000))
		}, closeTooBig},
		{"bad utf8", func(c *client, t *testing.T) { c.send(t, true, opText, []byte{0xff}) }, closeInvalidData},
		{"stray continuation", func(c *client, t *testing.T) { c.send(t, true, opContinuation, nil) }, closeProtocol},
		{"fragmented control", func(c *client, t *testing.T) { c.send(t, false, opPing, nil) }, closeProtocol},
		{"reserved bits", func(c *client, t *testing.T) { _, _ = c.nc.Write([]byte{0xC1, 0x80, 0, 0, 0, 0}) }, closeProtocol},
		{"unmasked", func(c *client, t *testing.T) { _, _ = c.nc.Write([]byte{0x81, 0x01, 'a'}) }, closeProtocol},
		{"bad close code", func(c *client, t *testing.T) { c.send(t, true, opClose, binary.BigEndian.AppendUint16(nil, 1005)) }, closeProtocol},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := dial(t, newTestServer(t, Config{MaxMessageBytes: 1024}), nil)
			tc.do(c, t)
			c.expectClose(t, tc.code)
		})
	}
}

func TestHandshakeRejections(t *testing.T) {
	srv := newTestServer(t, Config{AllowedOrigins: []string{"https://app.example"}})
	for _, tc := range []struct {
		name   string
		method string
		hdr    map[string]string
		status int
	}{
		{"not an upgrade", "GET", nil, http.StatusUpgradeRequired},
		{"wrong version", "GET", map[string]string{"Upgrade": "websocket", "Connection": "Upgrade", "Sec-WebSocket-Version": "8"}, http.StatusUpgradeRequired},
		{"bad key", "GET", map[string]string{"Upgrade": "websocket", "Connection": "Upgrade", "Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "x"}, http.StatusBadRequest},
		{"post", "POST", nil, http.StatusMethodNotAllowed},
		{"foreign origin", "GET", map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(tc.method, srv.URL, nil)
			for k, v := range tc.hdr {
				req.Header.Set(k, v)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("status %d, want %d", resp.StatusCode, tc.status)
			}
		})
	}
	dial(t, srv, http.Header{"Origin": {"https://app.example"}})
	dial(t, srv, http.Header{"Origin": {"http://localhost:3000"}})
}

func TestConcurrentCalls(t *testing.T) {
	c := dial(t, newTestServer(t, Config{MaxInFlight: 4}), nil)
	const n = 20
	var mu sync.Mutex
	for i := range n {
		mu.Lock()
		c.send(t, true, opText, fmt.Appendf(nil, `{"id":%d,"method":"slow","input":{"ms":%d}}`, i, (n-i)%5))
		mu.Unlock()
	}
	seen := map[float64]bool{}
	for len(seen) < n {
		op, p := c.read(t)
		if op != opText {
			continue
		}
		var out struct {
			ID float64 `json:"id"`
		}
		if err := json.Unmarshal(p, &out); err != nil {
			t.Fatal(err)
		}
		seen[out.ID] = true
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
	app := core.New(core.App{}, ch)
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

func TestAttachDuplicateMethod(t *testing.T) {
	app := core.New(core.App{}, New(Config{}))
	noop := func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil }
	app.WS("a").Branch().WS("b").Command(noop)
	app.WS("a.b").Command(noop)
	if err := app.Build(); err == nil {
		t.Fatal("want duplicate method error")
	}
}

type nopConn struct{ net.Conn }

func (nopConn) Write(p []byte) (int, error)      { return len(p), nil }
func (nopConn) SetReadDeadline(time.Time) error  { return nil }
func (nopConn) SetWriteDeadline(time.Time) error { return nil }

func FuzzReadMessage(f *testing.F) {
	f.Add([]byte{0x81, 0x82, 1, 2, 3, 4, 'a' ^ 1, 'b' ^ 2})
	f.Add([]byte{0x01, 0x81, 0, 0, 0, 0, 'a', 0x80, 0x81, 0, 0, 0, 0, 'b'})
	f.Add([]byte{0x89, 0x80, 0, 0, 0, 0, 0x88, 0x82, 0, 0, 0, 0, 0x03, 0xE8})
	f.Add([]byte{0x81, 0xFF, 0x7F, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF})
	f.Fuzz(func(t *testing.T, data []byte) {
		c := &conn{br: bufio.NewReader(bytes.NewReader(data)), nc: nopConn{}, maxMessage: 1 << 12}
		for range 8 {
			msg, err := c.readMessage()
			if err != nil {
				return
			}
			if int64(len(msg)) > c.maxMessage {
				t.Fatalf("message of %d bytes exceeds the limit", len(msg))
			}
		}
	})
}

func TestMountedOnWeb(t *testing.T) {
	app := core.New(core.App{}, web.New(web.Config{}), New(Config{}))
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

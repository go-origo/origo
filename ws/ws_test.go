package ws

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gowuwu/gowuwu/core"
	"github.com/gowuwu/gowuwu/internal/channel"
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
	nc   net.Conn
	br   *bufio.Reader
	resp *http.Response
}

func dial(t *testing.T, srv *httptest.Server, hdr http.Header) *client {
	t.Helper()
	path := "/"
	if _, direct := srv.Config.Handler.(*Server); !direct {
		path = "/ws"
	}
	return dialAddr(t, srv.Listener.Addr().String(), path, hdr)
}

func dialAddr(t *testing.T, addr, path string, hdr http.Header) *client {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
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
	return &client{nc, br, resp}
}

func (c *client) send(t *testing.T, fin bool, op byte, payload []byte) {
	t.Helper()
	first := op // may carry rsv1Bit
	if fin {
		first |= finBit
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
	if h[0]&rsv1Bit != 0 {
		var err error
		if p, err = inflate(p, 1<<30); err != nil {
			t.Fatal(err)
		}
	}
	return h[0] & (rsv1Bit | 0x0F), p // compressed frames keep rsv1Bit in op
}

func (c *client) call(t *testing.T, msg string) map[string]any {
	t.Helper()
	c.send(t, true, opText, []byte(msg))
	return c.reply(t, opText)
}

// reply reads the next data message, which must use opcode want.
func (c *client) reply(t *testing.T, want byte) map[string]any {
	t.Helper()
	for {
		op, p := c.read(t)
		if op == opPing {
			continue
		}
		if op != want {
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
		{"too big", func(c *client, t *testing.T) { c.send(t, true, opText, bytes.Repeat([]byte("a"), 2048)) }, closeTooBig},
		{"too big across fragments", func(c *client, t *testing.T) {
			c.send(t, false, opText, bytes.Repeat([]byte("a"), 1000))
			c.send(t, true, opContinuation, bytes.Repeat([]byte("a"), 1000))
		}, closeTooBig},
		{"bad utf8", func(c *client, t *testing.T) { c.send(t, true, opText, []byte{0xff}) }, closeInvalidData},
		{"stray continuation", func(c *client, t *testing.T) { c.send(t, true, opContinuation, nil) }, closeProtocol},
		{"fragmented control", func(c *client, t *testing.T) { c.send(t, false, opPing, nil) }, closeProtocol},
		{"rsv1 without compression", func(c *client, t *testing.T) { _, _ = c.nc.Write([]byte{0xC1, 0x80, 0, 0, 0, 0}) }, closeProtocol},
		{"rsv2", func(c *client, t *testing.T) { _, _ = c.nc.Write([]byte{0xA1, 0x80, 0, 0, 0, 0}) }, closeProtocol},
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
	for _, tc := range []struct {
		host, origin string
		want         int
	}{
		{"api.example.com", "http://localhost:3000", http.StatusForbidden},
		{"localhost:8080", "http://localhost:3000", http.StatusSwitchingProtocols},
		{"api.example.com", "https://API.EXAMPLE.COM", http.StatusSwitchingProtocols},
	} {
		req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = tc.host
		req.Header.Set("Origin", tc.origin)
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Sec-WebSocket-Version", "13")
		req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("host %s origin %s = %d, want %d", tc.host, tc.origin, resp.StatusCode, tc.want)
		}
	}
}

func saturatedServer(t *testing.T, slots int) (*Server, *client, chan struct{}, <-chan struct{}) {
	t.Helper()
	ch := New(Config{MaxInFlight: slots})
	app := core.New(core.App{}, ch)
	entered := make(chan struct{}, slots)
	canceled := make(chan struct{}, slots)
	release := make(chan struct{})
	app.WS("wait").Command(func(ctx context.Context, _ core.NoInput) (bool, core.NoErrors) {
		entered <- struct{}{}
		select {
		case <-release:
			return true, nil
		case <-ctx.Done():
			canceled <- struct{}{}
			return false, nil
		}
	})
	h, err := Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := dial(t, srv, nil)
	for i := range slots {
		c.send(t, true, opText, fmt.Appendf(nil, `{"id":%d,"method":"wait"}`, i+1))
	}
	for range slots {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("command did not start")
		}
	}
	return ch, c, release, canceled
}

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

// maskedFrame builds a client frame with a zero mask key.
func maskedFrame(first byte, payload []byte) []byte {
	return append([]byte{first, 0x80 | byte(len(payload)), 0, 0, 0, 0}, payload...)
}

func FuzzReadMessage(f *testing.F) {
	f.Add([]byte{0x81, 0x82, 1, 2, 3, 4, 'a' ^ 1, 'b' ^ 2}, false)
	f.Add([]byte{0x01, 0x81, 0, 0, 0, 0, 'a', 0x80, 0x81, 0, 0, 0, 0, 'b'}, false)
	f.Add([]byte{0x89, 0x80, 0, 0, 0, 0, 0x88, 0x82, 0, 0, 0, 0, 0x03, 0xE8}, false)
	f.Add([]byte{0x81, 0xFF, 0x7F, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}, false)
	f.Add([]byte{0x82, 0x81, 0, 0, 0, 0, 0xFF}, false)
	f.Add(maskedFrame(0xC1, deflate([]byte(`{"id":1,"method":"echo"}`))), true)
	f.Add(maskedFrame(0xC2, deflate(bytes.Repeat([]byte{0}, 1<<14))), true)
	half := deflate([]byte(`{"id":1,"method":"echo","input":{"text":"split"}}`))
	f.Add(append(maskedFrame(0x41, half[:5]), maskedFrame(0x80, half[5:])...), true)
	f.Fuzz(func(t *testing.T, data []byte, compressed bool) {
		c := &conn{br: bufio.NewReader(bytes.NewReader(data)), nc: nopConn{}, maxMessage: 1 << 12, deflate: compressed}
		for range 8 {
			_, msg, err := c.readMessage()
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

func TestBinaryMessages(t *testing.T) {
	c := dial(t, newTestServer(t, Config{}), nil)
	c.send(t, true, opBinary, []byte(`{"id":1,"method":"echo","input":{"text":"bin"}}`))
	if got := c.reply(t, opBinary); got["output"].(map[string]any)["text"] != "bin" {
		t.Fatalf("got %v", got)
	}
	c.send(t, true, opBinary, []byte{0xff}) // binary payloads skip the UTF-8 check but must be JSON
	if got := c.reply(t, opBinary); got["error"].(map[string]any)["code"] != "bad_request" {
		t.Fatalf("got %v", got)
	}
}

func TestMethodsList(t *testing.T) {
	c := dial(t, newTestServer(t, Config{}), nil)
	got := c.call(t, `{"id":"m","method":"$methods"}`)
	list, ok := got["output"].([]any)
	if !ok || len(list) != 3 {
		t.Fatalf("got %v", got)
	}
	var names []string
	for _, m := range list {
		names = append(names, m.(map[string]any)["method"].(string))
	}
	if strings.Join(names, ",") != "echo,slow,todo.gone" {
		t.Fatalf("methods %v", names)
	}
	echo := list[0].(map[string]any)
	in, _ := json.Marshal(echo["inputSchema"], json.Deterministic(true))
	out, _ := json.Marshal(echo["outputSchema"], json.Deterministic(true))
	if !strings.Contains(string(in), `"required":["text"]`) || strings.Contains(string(in), "X-Token") ||
		!strings.Contains(string(out), `"token"`) {
		t.Fatalf("schemas: in %s out %s", in, out)
	}
	if _, has := list[2].(map[string]any)["outputSchema"]; has {
		t.Fatal("todo.gone has no output, so no outputSchema")
	}
}

func TestSubprotocols(t *testing.T) {
	srv := newTestServer(t, Config{Subprotocols: []string{"v2.gowuwu", "v1.gowuwu"}})
	for _, tc := range []struct{ offer, want string }{
		{"v1.gowuwu, v2.gowuwu", "v2.gowuwu"}, // the server's preference wins
		{"other, v1.gowuwu", "v1.gowuwu"},
		{"other", ""},
		{"", ""},
	} {
		hdr := http.Header{}
		if tc.offer != "" {
			hdr.Set("Sec-WebSocket-Protocol", tc.offer)
		}
		if got := dial(t, srv, hdr).resp.Header.Get("Sec-WebSocket-Protocol"); got != tc.want {
			t.Errorf("offer %q: got %q, want %q", tc.offer, got, tc.want)
		}
	}
}

func TestCompressionNegotiation(t *testing.T) {
	on := newTestServer(t, Config{Compression: true})
	for _, tc := range []struct{ offer, want string }{
		{"permessage-deflate", "permessage-deflate; server_no_context_takeover; client_no_context_takeover"},
		{"permessage-deflate; client_max_window_bits", "permessage-deflate; server_no_context_takeover; client_no_context_takeover"},
		{"permessage-deflate; server_max_window_bits=10, permessage-deflate; server_max_window_bits=15",
			"permessage-deflate; server_no_context_takeover; client_no_context_takeover; server_max_window_bits=15"},
		{"permessage-deflate; server_max_window_bits=10", ""},
		{"permessage-deflate; unknown", ""},
		{"permessage-deflate; client_no_context_takeover; client_no_context_takeover", ""},
		{"x-webkit-deflate-frame", ""},
	} {
		got := dial(t, on, http.Header{"Sec-WebSocket-Extensions": {tc.offer}}).resp.Header.Get("Sec-WebSocket-Extensions")
		if got != tc.want {
			t.Errorf("offer %q: got %q, want %q", tc.offer, got, tc.want)
		}
	}
	off := dial(t, newTestServer(t, Config{}), http.Header{"Sec-WebSocket-Extensions": {"permessage-deflate"}})
	if got := off.resp.Header.Get("Sec-WebSocket-Extensions"); got != "" {
		t.Fatalf("compression is opt-in, got %q", got)
	}
}

func TestCompressedMessages(t *testing.T) {
	srv := newTestServer(t, Config{Compression: true, MaxMessageBytes: 64 << 10})
	deflated := http.Header{"Sec-WebSocket-Extensions": {"permessage-deflate"}}
	long := strings.Repeat("compress me ", 100)

	c := dial(t, srv, deflated)
	c.send(t, true, opText|rsv1Bit, deflate(fmt.Appendf(nil, `{"id":1,"method":"echo","input":{"text":%q}}`, long)))
	op, p := c.read(t)
	if op != opText|rsv1Bit {
		t.Fatalf("a long reply should be compressed, got op %#x", op)
	}
	if !strings.Contains(string(p), long) {
		t.Fatalf("got %q", p)
	}
	c.send(t, true, opText, []byte(`{"id":2,"method":"echo","input":{"text":"short"}}`)) // uncompressed still works
	if op, _ := c.read(t); op != opText {
		t.Fatalf("a short reply should not be compressed, got op %#x", op)
	}
	msg := deflate([]byte(`{"id":3,"method":"echo","input":{"text":"frag"}}`))
	c.send(t, false, opBinary|rsv1Bit, msg[:4])
	c.send(t, true, opContinuation, msg[4:])
	if got := c.reply(t, opBinary); got["output"].(map[string]any)["text"] != "frag" {
		t.Fatalf("got %v", got)
	}

	for _, tc := range []struct {
		name string
		do   func(*client, *testing.T)
		code uint16
	}{
		{"decompression bomb", func(c *client, t *testing.T) {
			bomb := deflate(bytes.Repeat([]byte("a"), 8<<20))
			if len(bomb) > 64<<10 {
				t.Fatalf("bomb is %d bytes compressed", len(bomb))
			}
			c.send(t, true, opText|rsv1Bit, bomb)
		}, closeTooBig},
		{"rsv1 on continuation", func(c *client, t *testing.T) {
			c.send(t, false, opText|rsv1Bit, msg[:4])
			c.send(t, true, opContinuation|rsv1Bit, msg[4:])
		}, closeProtocol},
		{"rsv1 on control", func(c *client, t *testing.T) { c.send(t, true, opPing|rsv1Bit, nil) }, closeProtocol},
		{"corrupt", func(c *client, t *testing.T) { c.send(t, true, opText|rsv1Bit, []byte{0xff, 0xff, 0xff}) }, closeInvalidData},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := dial(t, srv, deflated)
			tc.do(c, t)
			c.expectClose(t, tc.code)
		})
	}
}

// serveWeb runs the app's web server until the returned cancel is called.
func serveWeb(t *testing.T, cfg web.Config, register func(*core.App)) (addr string, stop func() error) {
	t.Helper()
	ready := make(chan string, 1)
	cfg.Addr, cfg.DisableStartupMessage = "127.0.0.1:0", true
	cfg.OnReady = func(a string) { ready <- a }
	app := core.New(core.App{}, web.New(cfg), New(Config{}))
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

func TestStrictRequestInput(t *testing.T) {
	c := dial(t, newTestServer(t, Config{}), nil)
	for _, tc := range []struct{ msg, code string }{
		{`{"id":1,"method":"todo.gone","input":{"extra":1}}`, "invalid_input"},
		{`{"id":1,"method":"todo.gone","input":[]}`, "invalid_input"},
		{`{"id":1,"method":"todo.gone","params":{}}`, "bad_request"},
	} {
		if got := c.call(t, tc.msg); got["error"].(map[string]any)["code"] != tc.code {
			t.Errorf("%s = %v, want %s", tc.msg, got, tc.code)
		}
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

func TestAttachTwice(t *testing.T) {
	ch := New(Config{})
	if err := core.New(core.App{}, ch).Build(); err != nil {
		t.Fatal(err)
	}
	if err := core.New(core.App{}, ch).Build(); err == nil || !strings.Contains(err.Error(), "already attached") {
		t.Fatalf("second Build = %v", err)
	}
}

type needLogin struct {
	core.Unauthenticated[needLogin]
}
type authUser string

func TestHeaderResolverBeforeUnusedInput(t *testing.T) {
	app := core.New(core.App{}, New(Config{}))
	app.Resolver("auth", func(_ context.Context, in struct {
		Token string `ws:"header=Authorization"`
	}) (authUser, core.Err[needLogin]) {
		if in.Token == "" {
			return "", needLogin{}
		}
		return authUser(in.Token), nil
	})
	app.WS("secure").Command(func(_ context.Context, in struct {
		User authUser `ext:"auth"`
	}) (authUser, core.NoErrors) {
		return in.User, nil
	})
	h, err := Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	msg := `{"id":1,"method":"secure","input":{"extra":1}}`
	c := dial(t, srv, nil)
	if got := c.call(t, msg); got["error"].(map[string]any)["code"] != "need_login" {
		t.Fatalf("without auth = %v", got)
	}
	c = dial(t, srv, http.Header{"Authorization": {"ada"}})
	if got := c.call(t, msg); got["error"].(map[string]any)["code"] != "invalid_input" {
		t.Fatalf("with auth = %v", got)
	}
	if got := c.call(t, `{"id":2,"method":"secure","input":{}}`); got["output"] != "ada" {
		t.Fatalf("with auth and empty input = %v", got)
	}
}

func TestDisableMethods(t *testing.T) {
	c := dial(t, newTestServer(t, Config{DisableMethods: true}), nil)
	got := c.call(t, `{"id":"m","method":"$methods"}`)
	if got["error"].(map[string]any)["code"] != "unknown_method" {
		t.Fatalf("$methods = %v", got)
	}
	if got := c.call(t, `{"id":"e","method":"echo","input":{"text":"ok"}}`); got["output"].(map[string]any)["text"] != "ok" {
		t.Fatalf("echo = %v", got)
	}
}

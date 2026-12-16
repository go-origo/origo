package ws

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
)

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
	srv := newTestServer(t, Config{AllowedHosts: []string{"api.example.com"}, AllowedOrigins: []string{"https://app.example"}})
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
		{"localhost:8080", "http://localhost:3000", http.StatusForbidden},
		{"localhost:8080", "http://localhost:8080", http.StatusSwitchingProtocols},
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
	app := boot.New(core.App{}, ch)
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

func TestSubprotocols(t *testing.T) {
	srv := newTestServer(t, Config{Subprotocols: []string{"v2.origo", "v1.origo"}})
	for _, tc := range []struct{ offer, want string }{
		{"v1.origo, v2.origo", "v2.origo"}, // the server's preference wins
		{"other, v1.origo", "v1.origo"},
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

func TestInvalidServerConfig(t *testing.T) {
	for name, srv := range map[string]*Server{
		"zero value":          {},
		"invalid subprotocol": New(Config{Subprotocols: []string{"two words"}}),
	} {
		t.Run(name, func(t *testing.T) {
			if err := boot.New(core.App{}, srv).Build(); err == nil {
				t.Fatal("Build accepted an invalid server")
			}
		})
	}
}

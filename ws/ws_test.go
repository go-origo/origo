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
	"testing"
	"time"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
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
	app := boot.New(core.App{}, ch)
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
	fmt.Fprintf(&b, "GET %s HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: keep-alive, Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n", path, key)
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

func TestAttachDuplicateMethod(t *testing.T) {
	app := boot.New(core.App{}, New(Config{}))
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

func TestAttachTwice(t *testing.T) {
	ch := New(Config{})
	if err := boot.New(core.App{}, ch).Build(); err != nil {
		t.Fatal(err)
	}
	if err := boot.New(core.App{}, ch).Build(); err == nil || !strings.Contains(err.Error(), "already attached") {
		t.Fatalf("second Build = %v", err)
	}
}

type needLogin struct {
	core.Unauthenticated[needLogin]
}
type authUser string

func TestHeaderResolverBeforeUnusedInput(t *testing.T) {
	app := boot.New(core.App{}, New(Config{}))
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

func TestRedirectOutput(t *testing.T) {
	app := boot.New(core.App{}, New(Config{}))
	app.WS("open").Command(func(context.Context, core.NoInput) (core.Redirect, core.NoErrors) {
		return core.Redirect{URL: "https://app.example.com/invoices/42"}, nil
	})
	h, err := Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	if got := dial(t, srv, nil).call(t, `{"id":1,"method":"open"}`); got["output"] != "https://app.example.com/invoices/42" {
		t.Fatalf("reply = %v, want the URL as the output", got)
	}
}

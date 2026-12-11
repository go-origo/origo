package ws

import (
	"context"
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

func handshakeRequest() *http.Request {
	r := httptest.NewRequest(http.MethodGet, "http://localhost/ws", nil)
	r.Header.Set("Connection", "keep-alive, Upgrade")
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("Sec-WebSocket-Version", "13")
	r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	return r
}

func FuzzHandshake(f *testing.F) {
	f.Add("keep-alive, Upgrade", "13", "dGhlIHNhbXBsZSBub25jZQ==", "http://localhost", "chat", "permessage-deflate")
	f.Add("", "12", "invalid", "https://example.org", "", "")
	s := New(Config{Compression: true, Subprotocols: []string{"chat"}})
	f.Fuzz(func(t *testing.T, connection, version, key, origin, protocol, ext string) {
		if len(connection)+len(version)+len(key)+len(origin)+len(protocol)+len(ext) > 16384 {
			t.Skip()
		}
		r := handshakeRequest()
		r.Header.Set("Connection", connection)
		r.Header.Set("Sec-WebSocket-Version", version)
		r.Header.Set("Sec-WebSocket-Key", key)
		r.Header.Set("Origin", origin)
		r.Header.Set("Sec-WebSocket-Protocol", protocol)
		r.Header.Set("Sec-WebSocket-Extensions", ext)
		_ = s.subprotocol(r.Header)
		_, _ = deflateResponse(r.Header)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		switch w.Code {
		case http.StatusBadRequest, http.StatusForbidden, http.StatusUpgradeRequired, http.StatusHTTPVersionNotSupported:
		default:
			t.Fatalf("unexpected handshake status %d", w.Code)
		}
	})
}

func dispatchTestServer(t testing.TB) *Server {
	t.Helper()
	s := New(Config{})
	app := core.New(channel.Key{}, core.App{}, s)
	app.WS("echo").Command(func(_ context.Context, in echoIn) (echoOut, core.NoErrors) {
		return echoOut(in), nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	return s
}

func FuzzDispatch(f *testing.F) {
	s := dispatchTestServer(f)
	f.Add([]byte(`{"id":1,"method":"echo","input":{"text":"hello"}}`))
	f.Add([]byte(`{"id":1,"method":"echo","input":{"text":5}}`))
	f.Add([]byte(`{"id":"methods","method":"$methods"}`))
	f.Add([]byte(`{"id":[],"method":"echo"}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 65536 {
			t.Skip()
		}
		req, err := parseRequest(raw)
		var out []byte
		switch {
		case err != nil:
			out = encodeError(req.ID, err)
		case req.Method == methodsMethod:
			out = reply(req.ID, "output", s.list)
		case s.methods[req.Method] != nil:
			out = s.call(t.Context(), handshakeRequest(), s.methods[req.Method], req)
		default:
			out = encodeError(req.ID, errUnknownMethod)
		}
		if !jsontext.Value(out).IsValid() {
			t.Fatalf("invalid JSON response %q", out)
		}
	})
}

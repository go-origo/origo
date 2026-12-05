package ws

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func BenchmarkHandshakeHeaders(b *testing.B) {
	s := New(Config{Compression: true, Subprotocols: []string{"chat"}})
	r := handshakeRequest()
	r.Header.Set("Sec-WebSocket-Protocol", "unknown, chat")
	r.Header.Set("Sec-WebSocket-Extensions", "permessage-deflate; client_max_window_bits")
	b.ReportAllocs()
	for b.Loop() {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != http.StatusHTTPVersionNotSupported {
			b.Fatalf("ServeHTTP = %d", w.Code)
		}
		_ = s.subprotocol(r.Header)
		_, _ = deflateResponse(r.Header)
	}
}

func BenchmarkDispatchJSON(b *testing.B) {
	s := dispatchTestServer(b)
	r := handshakeRequest()
	data := []byte(`{"id":1,"method":"echo","input":{"text":"hello"}}`)
	b.ReportAllocs()
	for b.Loop() {
		req, err := parseRequest(data)
		if err != nil {
			b.Fatal(err)
		}
		_ = s.call(b.Context(), r, s.methods[req.Method], req)
	}
}

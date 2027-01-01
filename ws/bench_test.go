package ws

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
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

func BenchmarkPubSubFanout(b *testing.B) {
	ctx := b.Context()
	payload := []byte(`{"id":42,"title":"` + strings.Repeat("broadcast payload text ", 40) + `"}`)
	for _, mode := range []string{"plain", "deflate"} {
		for _, n := range []int{1000, 5000} {
			b.Run(fmt.Sprintf("%s/subs=%d", mode, n), func(b *testing.B) {
				compress := mode == "deflate"
				s := New(Config{Compression: compress})
				s.broker = core.NewMemoryBroker()
				subs := make([]*connSubs, n)
				conns := make([]conn, n)
				for i := range n {
					cs := newConnSubs(s.cfg.MaxPending, func() {}, func() {})
					cs.deflate = compress
					if err := cs.subscribe(ctx, s, subKey{topic: "todo.created"}, "todo.created", opText); err != nil {
						b.Fatal(err)
					}
					subs[i] = cs
					conns[i] = conn{nc: nopConn{}, deflate: compress}
				}
				b.Cleanup(func() {
					for _, cs := range subs {
						cs.closeAll()
					}
				})
				b.ReportAllocs()
				for b.Loop() {
					if err := s.broker.Publish(ctx, "todo.created", payload); err != nil {
						b.Fatal(err)
					}
					for i, cs := range subs {
						frame := <-cs.outbound
						if err := conns[i].write(frame.op, frame.payload); err != nil {
							b.Fatal(err)
						}
					}
				}
			})
		}
	}
}

func BenchmarkUnmask1MiB(b *testing.B) {
	payload := make([]byte, 1<<20)
	key := [4]byte{0x37, 0xfa, 0x21, 0x3d}
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		unmask(payload, key)
	}
}

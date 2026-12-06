package mcp_test

import (
	"net/http"
	"testing"

	"github.com/origo-go/origo/mcp"
)

func BenchmarkHTTPTools(b *testing.B) {
	h := httpServer(b, mcp.Config{})
	for _, tc := range []struct{ name, body string }{
		{"List", listReq},
		{"Call", callReq("echo", `{"name":"demo"}`)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if w := post(h, tc.body); w.Code != http.StatusOK {
					b.Fatalf("status = %d", w.Code)
				}
			}
		})
	}
}

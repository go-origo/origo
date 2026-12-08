package channel

import (
	"net/http"
	"testing"
)

func TestBrowserRequestAllowed(t *testing.T) {
	for _, tc := range []struct {
		name, host string
		origin     []string
		allowed    bool
	}{
		{"local client", "127.0.0.1:8080", nil, true},
		{"local browser", "[::1]:8080", []string{"http://[::1]:8080"}, true},
		{"configured host", "api.example:8443", nil, true},
		{"configured cross-origin", "api.example:8443", []string{"https://ui.example"}, true},
		{"unexpected port", "api.example:443", nil, false},
		{"unknown authority", "other.example", nil, false},
		{"unknown authority with matching origin", "other.example", []string{"https://other.example"}, false},
		{"foreign origin", "localhost", []string{"https://other.example"}, false},
		{"multiple origins", "localhost", []string{"http://localhost", "http://localhost"}, false},
		{"malformed host", "localhost/path", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &http.Request{Host: tc.host, Header: http.Header{"Origin": tc.origin}}
			if got := BrowserRequestAllowed(r, []string{"api.example:8443"}, []string{"https://ui.example"}); got != tc.allowed {
				t.Fatalf("allowed = %t, want %t", got, tc.allowed)
			}
		})
	}
}

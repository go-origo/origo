package channel

import (
	"crypto/tls"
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
		{"loopback origin on another port", "127.0.0.1:8080", []string{"http://127.0.0.1:9999"}, false},
		{"localhost origin on another port", "localhost:8080", []string{"http://localhost:9999"}, false},
		{"loopback origin without the port", "localhost:8080", []string{"http://localhost"}, false},
		{"another loopback name", "127.0.0.1:8080", []string{"http://localhost:8080"}, false},
		{"same origin behind a TLS proxy", "localhost:8443", []string{"https://localhost:8443"}, true},
		{"configured local origin", "localhost:8080", []string{"https://ui.example"}, true},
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

// A TLS server's own pages are https: a plain page with the same host is another
// origin, on port 80 when the host names none.
func TestBrowserRequestAllowedOverTLS(t *testing.T) {
	for origin, want := range map[string]bool{"https://localhost": true, "http://localhost": false} {
		r := &http.Request{Host: "localhost", TLS: &tls.ConnectionState{}, Header: http.Header{"Origin": {origin}}}
		if got := BrowserRequestAllowed(r, nil, nil); got != want {
			t.Errorf("Origin %s over TLS = %t, want %t", origin, got, want)
		}
	}
}

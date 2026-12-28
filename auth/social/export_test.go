package social

import (
	"net/http"
	"testing"
)

// ReplaceProviders sends the requests to the providers to transport for the rest of t.
func ReplaceProviders(t *testing.T, transport http.RoundTripper) {
	httpClient.Transport = transport
	t.Cleanup(func() { httpClient.Transport = nil })
}

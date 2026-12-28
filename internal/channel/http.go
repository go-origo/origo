package channel

import (
	"net/http"
	"strings"
)

// ServerWriter returns the writer that w wraps, followed through Unwrap to the end.
// Pass it to http.MaxBytesReader: only net/http's own writer can close the connection
// after a body over the limit. With a wrapper, the server first reads on, and the
// client gets no answer until it has sent more or the read times out.
func ServerWriter(w http.ResponseWriter) http.ResponseWriter {
	for {
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return w
		}
		w = u.Unwrap()
	}
}

// IsWebSocketUpgrade reports whether r asks to open a WebSocket (RFC 6455 section 4.1).
func IsWebSocketUpgrade(r *http.Request) bool {
	return r.Method == http.MethodGet && hasToken(r.Header["Upgrade"], "websocket") && hasToken(r.Header["Connection"], "upgrade")
}

func hasToken(lists []string, token string) bool {
	for _, list := range lists {
		for t := range strings.SplitSeq(list, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

package web

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-origo/origo/internal/observe"
)

// errPanicked ends the op of a request whose handler panicked. The panic itself
// goes on to net/http.
var errPanicked = errors.New("web: the handler panicked or aborted")

// observe reports each request to the app's observers, around the middleware and
// CrossOrigin and CORS, so that they also see the requests those answer.
func (s *Server) observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, end := observe.Start(r.Context(), observe.Op{Kind: observe.Request, Name: s.requestName(r), Data: r})
		rw := &rawWriter{ResponseWriter: w}
		err := errPanicked
		defer func() {
			status := rw.status
			switch {
			case status != 0:
			case rw.hijacked:
				status = http.StatusSwitchingProtocols
			case err == nil:
				status = http.StatusOK // net/http writes it for a handler that wrote nothing
			default:
				end(err)
				return
			}
			end(err, slog.Int("status", status))
		}()
		outer := r
		r = r.WithContext(ctx)
		defer func() { outer.Pattern, outer.MultipartForm = r.Pattern, r.MultipartForm }() // as inApp does
		next.ServeHTTP(rw.wrap(), r)
		err = nil
	})
}

// renameRequest names the op of a request after the path that is left when the
// middleware, such as http.StripPrefix, has run.
func (s *Server) renameRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observe.Rename(r.Context(), s.requestName(r))
		next.ServeHTTP(w, r)
	})
}

// requestName is the method and route pattern of r, such as "GET /orders/{id}", or
// the method alone without a route. The path and an unknown method come from the
// client, so neither is in it.
func (s *Server) requestName(r *http.Request) string {
	method := r.Method
	if methodIndex(method) < 0 {
		method = "HTTP"
	}
	h, pattern := s.muxFor(r).Handler(r)
	// Each route is a HandlerFunc of markHandled. For the mux's own redirects the
	// pattern can be the path.
	if _, ok := h.(http.HandlerFunc); !ok || pattern == "" {
		return method
	}
	if _, path, ok := strings.Cut(pattern, " "); ok {
		pattern = path
	}
	return method + " " + strings.TrimSuffix(pattern, "{$}")
}

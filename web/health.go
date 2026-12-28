package web

import (
	"io"
	"net/http"
)

const healthPage = `<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><title>Application up</title></head><body>Application up</body></html>`

// health answers GET and HEAD requests for path before next sees them.
func health(path string, next http.Handler) http.Handler {
	pattern := routePattern(http.MethodGet, path)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path || r.Method != http.MethodGet && r.Method != http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		r.Pattern = pattern
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header()["X-Content-Type-Options"] = nosniffHeader
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, healthPage)
		}
	})
}

// Package ui serves the playground page of the todoapp.
package ui

import (
	_ "embed"
	"net/http"
)

//go:embed index.html
var uiHTML []byte

// Middleware serves the playground page at / and passes other requests on.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write(uiHTML)
			}
			return
		}
		next.ServeHTTP(w, r)
	})
}

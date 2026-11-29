// Package health is an extension that really needs HTTP, so its App says so.
package health

import (
	"net/http"

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/web"
)

type App struct {
	gowuwu.Core[App]
	web.Routes[App]
}

func Check(a *App) {
	a.Handle("GET /health", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
}

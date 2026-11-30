// Package health is an extension that really needs HTTP, so its Needs says so.
package health

import (
	"net/http"

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/web"
)

type Needs struct {
	gowuwu.Core[Needs]
	web.Routes[Needs]
}

func Check(a *Needs) {
	a.Handle("GET /health", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
}

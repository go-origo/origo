// Package health really needs HTTP, so its Needs says so. Without web.Routes in App, the app
// doesn't start, and the error says what to add.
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
		_, _ = w.Write([]byte("ok\n"))
	}))
}

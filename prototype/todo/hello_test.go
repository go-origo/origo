package main

import (
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/web"
	"net/http/httptest"
	"testing"
)

func hello(c *gowuwu.Ctx[gowuwu.NoInput]) (string, error) { return "hello", nil }
func TestHello(t *testing.T) {
	app := web.New()
	app.Add(hello).Get("/hello")
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/hello", nil))
	if w.Body.String() != `"hello"` {
		t.Fatal(w.Body.String())
	}
}

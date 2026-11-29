package main

import (
	"example.com/auth"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gowuwu/gowuwu"
)

// empty is an app without commands. Commands that use Ctx need every value in App.
func empty() *App { return gowuwu.NewApp[App](auth.Config{FindUser: new(DB).FindUser}) }

func newRecorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }
func newGet(path string) *http.Request        { return httptest.NewRequest("GET", path, nil) }

func build(t *testing.T, app interface{ Build() error }) {
	t.Helper()
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
}

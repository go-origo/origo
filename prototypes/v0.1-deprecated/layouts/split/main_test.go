package main

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"example.com/auth"
	"github.com/gowuwu/gowuwu"
	"layouts/split/notes"
)

func TestSplit(t *testing.T) {
	h, err := newServer().Handler()
	if err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{"/todos": `{"title":"x"}`, "/notes": `{"text":"x"}`} {
		for user, want := range map[string]string{"ada": "x by ada", "": "sign in first"} {
			r := httptest.NewRequest("POST", path, strings.NewReader(body))
			r.Header.Set("Authorization", user)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if !strings.Contains(w.Body.String(), want) || (user == "") != (w.Code == 401) {
				t.Error(path, user, w.Code, w.Body)
			}
		}
	}
	// a feature package is tested alone, without any App
	ctx := auth.WithUser(t.Context(), auth.User{Name: "bob"})
	if s, err := gowuwu.Test(ctx, notes.Create, notes.NewNote{Text: "x"}); s != "x by bob" || err != nil {
		t.Error(s, err)
	}
	if _, err := gowuwu.Test(t.Context(), notes.Create, notes.NewNote{}); !errors.Is(err, auth.ErrSignIn) {
		t.Error(err)
	}
}

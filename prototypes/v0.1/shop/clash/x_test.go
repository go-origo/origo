package clash

import (
	"net/http/httptest"
	"testing"

	"github.com/gowuwu/gowuwu"
)

func Test(t *testing.T) {
	a := gowuwu.NewApp[App]()
	a.Add(x).Get("/")
	h, err := a.Handler()
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	t.Log(w.Code, w.Body)
	if w.Body.String() != "\"enother\"\n" && w.Body.String() != `"enother"` {
		t.Error(w.Body)
	}
}

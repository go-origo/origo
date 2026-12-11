package web_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/web"
)

func FuzzHTTPRequest(f *testing.F) {
	type input struct {
		ID      int      `json:"id" http:"path=id" validate:"gt=0"`
		Limit   int      `json:"limit" http:"query=limit" validate:"gte=0"`
		Trace   string   `http:"header=X-Trace"`
		Session string   `http:"cookie=session"`
		Labels  []string `json:"labels" http:"body"`
	}
	type output struct {
		ID    int `json:"id"`
		Count int `json:"count"`
	}
	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
	app.HTTP("POST /widgets/{id}").Command(func(_ context.Context, in input) (output, core.NoErrors) {
		return output{in.ID, in.Limit + len(in.Trace) + len(in.Session) + len(in.Labels)}, nil
	})
	handler, err := web.Handler(app)
	if err != nil {
		f.Fatal(err)
	}
	f.Add("POST", "/widgets/42", "application/json", "request-42", "session=abc", "limit=2", []byte(`{"labels":["blue","green"]}`))
	f.Add("POST", "/widgets/1", "application/json; charset=utf-8", "", "session=1; session=2", "limit=%ZZ", []byte(`{"labels":false}`))
	f.Add("POST", "/widgets/bad", "text/plain", "\x00", "session=\"bad", "limit=-1", []byte("{"))
	f.Add("GET", "/widgets/42", "", "", "", "", []byte(""))
	f.Fuzz(func(t *testing.T, method, path, contentType, trace, cookie, query string, body []byte) {
		// Construct a valid request first so net/http's test helper never parses fuzzed text.
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		req.Method, req.URL.Path, req.URL.RawQuery = method, path, query
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("X-Trace", trace)
		req.Header.Set("Cookie", cookie)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code >= 500 {
			t.Fatalf("HTTP %d for method=%q path=%q query=%q: %s", rec.Code, method, path, query, rec.Body)
		}
	})
}

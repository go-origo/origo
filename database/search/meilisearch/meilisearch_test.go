package meilisearch

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/database/search"
)

const key = "s3cr3t/key"

type post struct{}

var index = &search.Index{
	Name:  "shop_posts",
	Model: reflect.TypeFor[post](),
	Key:   search.Field{Column: "id", Filter: true, Sort: true},
	Fields: []search.Field{
		{Column: "body", Match: search.Contains, Weight: 1},
		{Column: "title", Match: search.Contains, Weight: 3},
		{Column: "author_id", Filter: true},
		{Column: "id", Sort: true},
		{Column: "likes", Sort: true},
	},
}

type request struct {
	route string
	body  string
}

// serve returns an engine on a server that answers by "METHOD /path", and the
// requests it got.
func serve(t *testing.T, answers map[string]func(w http.ResponseWriter)) (search.Engine, *[]request) {
	t.Helper()
	var got []request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != "Bearer "+key {
			t.Errorf("Authorization = %q", auth)
		}
		body, _ := io.ReadAll(r.Body)
		route := r.Method + " " + r.URL.RequestURI()
		got = append(got, request{route, string(body)})
		answer, ok := answers[route]
		if !ok {
			t.Errorf("unexpected %s", route)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		answer(w)
	}))
	t.Cleanup(srv.Close)
	return at(t, srv.URL+"/ms/"), &got
}

func at(t *testing.T, address string) search.Engine {
	t.Helper()
	e, err := Driver.Open(strings.Replace(address, "://", "://:s3cr3t%2Fkey@", 1))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func answer(status int, body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func TestURL(t *testing.T) {
	for _, tt := range []struct {
		url      string
		ok       bool
		warnings int
	}{
		{"https://:KEYSECRET@search.example.com", true, 0},
		{"https://:KEYSECRET@search.example.com:7700/path/", true, 0},
		{"http://:KEYSECRET@127.0.0.1:7700", true, 0},
		{"http://:KEYSECRET@[::1]:7700", true, 0},
		{"http://localhost:7700", true, 1},
		{"http://:KEYSECRET@10.0.0.1:7700", true, 1},
		{"http://search.internal", true, 2},
		{"", false, 0},
		{"KEYSECRET", false, 0},
		{"meilisearch://:KEYSECRET@host", false, 0},
		{"https://KEYSECRET@host", false, 0},
		{"https://user:KEYSECRET@host", false, 0},
		{"https://:KEYSECRET@", false, 0},
		{"https://:KEYSECRET@:7700", false, 0},
		{"https://:KEYSECRET@host?key=x", false, 0},
		{"https://:KEYSECRET@host#x", false, 0},
		{"https://:KEYSECRET%0a@host", false, 0},
		{"https://:KEYSECRET%zz@host", false, 0},
	} {
		err := Driver.Validate(tt.url)
		if _, oerr := Driver.Open(tt.url); (err == nil) != tt.ok || (oerr == nil) != tt.ok {
			t.Errorf("%q: %v, %v", tt.url, err, oerr)
		}
		warnings := Driver.Deploy(tt.url)
		if len(warnings) != tt.warnings {
			t.Errorf("%q: warnings %q", tt.url, warnings)
		}
		if text := strings.Join(warnings, " "); strings.Contains(text, "KEYSECRET") || err != nil && strings.Contains(err.Error(), "KEYSECRET") {
			t.Errorf("the key is in %v or %q", err, text)
		}
	}
}

func TestSearch(t *testing.T) {
	e, got := serve(t, map[string]func(http.ResponseWriter){
		"POST /ms/indexes/shop_posts/search": answer(200, `{"hits":[{"id":9007199254740993},{"id":"b-2"}],"totalHits":12}`),
	})
	hits, err := e.Search(t.Context(), index, search.Request{
		Terms:   "tea",
		Filters: []search.Filter{{Column: "author_id", Value: int64(3)}, {Column: "likes", Op: search.NotIn, Values: []any{uint64(1), 2.5, "x"}}},
		Orders:  []search.Order{{Column: "likes"}},
		Offset:  20, Limit: 10, Count: true,
	})
	if want := (search.Hits{Keys: []string{"9007199254740993", "b-2"}, Total: 12}); err != nil || !reflect.DeepEqual(hits, want) {
		t.Errorf("Search = %+v, %v", hits, err)
	}
	same(t, (*got)[0].body, `{"q":"tea","attributesToRetrieve":["id"],"filter":"\"author_id\" = 3 AND \"likes\" NOT IN [1, 2.5, \"x\"] AND \"likes\" IS NOT NULL","sort":["likes:asc","id:desc"],"page":3,"hitsPerPage":10}`)
}

func same(t *testing.T, got, want string) {
	t.Helper()
	var g, w any
	if err := errors.Join(json.Unmarshal([]byte(got), &g), json.Unmarshal([]byte(want), &w)); err != nil || !reflect.DeepEqual(g, w) {
		t.Errorf("sent %s, want %s (%v)", got, want, err)
	}
}

func TestSyncIndex(t *testing.T) {
	reads := 0
	answers := map[string]func(http.ResponseWriter){
		"GET /ms/indexes/shop_posts/settings": func(w http.ResponseWriter) {
			if reads++; reads == 1 {
				answer(404, `{"code":"index_not_found"}`)(w)
				return
			}
			answer(200, `{"rankingRules":["words","sort","likes:desc"]}`)(w)
		},
		"POST /ms/indexes":                      answer(202, `{"taskUid":1}`),
		"GET /ms/tasks/1":                       answer(200, `{"status":"failed","error":{"code":"index_already_exists"}}`),
		"PATCH /ms/indexes/shop_posts/settings": answer(202, `{"taskUid":2}`),
	}
	polls := 0
	answers["GET /ms/tasks/2"] = func(w http.ResponseWriter) {
		if polls++; polls < 3 {
			answer(200, `{"status":"processing"}`)(w)
			return
		}
		answer(200, `{"status":"succeeded"}`)(w)
	}
	e, got := serve(t, answers)
	if err := e.SyncIndex(t.Context(), index); err != nil || polls != 3 {
		t.Fatalf("SyncIndex = %v after %d polls", err, polls)
	}
	same(t, (*got)[1].body, `{"uid":"shop_posts","primaryKey":"id"}`)
	same(t, (*got)[4].body, `{"searchableAttributes":["title","body"],"filterableAttributes":["id","author_id"],"sortableAttributes":["id","likes"],"rankingRules":["sort","words","likes:desc"]}`)
}

// A write waits for its task only when the ctx says so.
func TestWait(t *testing.T) {
	answers := map[string]func(http.ResponseWriter){
		"POST /ms/indexes/shop_posts/documents?primaryKey=id": answer(202, `{"taskUid":5}`),
		"GET /ms/tasks/5": answer(200, `{"status":"failed","error":{"code":"invalid_document_id","message":"Document identifier private is invalid"}}`),
	}
	e, got := serve(t, answers)
	docs := []search.Document{{Key: int64(1), Values: map[string]any{"id": int64(1), "title": "Tea"}}}
	if err := e.Upsert(t.Context(), index, docs); err != nil || len(*got) != 1 {
		t.Errorf("Upsert = %v after %v", err, *got)
	}
	same(t, (*got)[0].body, `[{"id":1,"title":"Tea"}]`)
	err := e.Upsert(search.WithWait(t.Context()), index, docs)
	if err == nil || !strings.Contains(err.Error(), "invalid_document_id") || strings.Contains(err.Error(), "private") {
		t.Errorf("Upsert that waits = %v", err)
	}
}

// A key that Meilisearch refuses does not keep the other documents out.
func TestKeys(t *testing.T) {
	const upsert, remove = "POST /ms/indexes/shop_posts/documents?primaryKey=id", "POST /ms/indexes/shop_posts/documents/delete-batch"
	e, got := serve(t, map[string]func(http.ResponseWriter){upsert: answer(202, `{"taskUid":5}`), remove: answer(202, `{"taskUid":6}`)})
	var docs []search.Document
	for _, key := range []any{"a@b.c", "good-Page_1", "", strings.Repeat("x", 512), int64(-3)} {
		docs = append(docs, search.Document{Key: key, Values: map[string]any{"id": key}})
	}
	err := e.Upsert(t.Context(), index, docs)
	refused, ok := errors.AsType[*search.KeyError](err)
	if !ok || len(refused.Keys) != 3 || !strings.Contains(err.Error(), `3 rows, which are not indexed: "a@b.c", ""`) || len(err.Error()) > 400 {
		t.Errorf("Upsert = %v", err)
	}
	same(t, (*got)[0].body, `[{"id":"good-Page_1"},{"id":-3}]`)
	if err := e.Delete(t.Context(), index, []any{"a@b.c", "b"}); err != nil {
		t.Error(err)
	}
	same(t, (*got)[1].body, `["b"]`)
	if err := errors.Join(e.Delete(t.Context(), index, []any{"a@b.c"}), nil); err != nil || len(*got) != 2 {
		t.Errorf("Delete of a refused key = %v after %d requests", err, len(*got))
	}
}

func TestErrors(t *testing.T) {
	const route = "POST /ms/indexes/shop_posts/search"
	message := `"message":"key ` + key + ` and private title"`
	for name, tt := range map[string]struct {
		answer      func(http.ResponseWriter)
		want        string
		unavailable bool
	}{
		"refused key":    {answer(403, `{"code":"invalid_api_key",`+message+`}`), "HTTP 403, invalid_api_key", false},
		"filter":         {answer(400, `{"code":"invalid_search_filter",`+message+`}`), "run search:index", false},
		"server error":   {answer(500, `{"code":"internal",`+message+`}`), "HTTP 500", true},
		"proxy":          {answer(502, "<html>"+key), "HTTP 502", true},
		"limited":        {answer(429, ""), "HTTP 429", true},
		"strange code":   {answer(400, `{"code":"`+key+`"}`), "HTTP 400", false},
		"not JSON":       {answer(200, "<html>"+key), "check SEARCH_URL", false},
		"cut":            {func(w http.ResponseWriter) { w.Header().Set("Content-Length", "99"); answer(200, `{"hits":[`)(w) }, "search", true},
		"redirect":       {func(w http.ResponseWriter) { w.Header().Set("Location", "https://example.com/"); w.WriteHeader(307) }, "HTTP 307", false},
		"a key in a map": {answer(200, `{"hits":[{"id":{"private":1}}]}`), "", false},
	} {
		t.Run(name, func(t *testing.T) {
			e, _ := serve(t, map[string]func(http.ResponseWriter){route: tt.answer})
			_, err := e.Search(t.Context(), index, search.Request{Limit: 10})
			if tt.want == "" {
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) || errors.Is(err, search.ErrUnavailable) != tt.unavailable {
				t.Fatalf("Search = %v", err)
			}
			if strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "private") {
				t.Errorf("the error tells too much: %v", err)
			}
			// An answer of Meilisearch is never the app's own 4xx.
			if public, ok := errors.AsType[*core.Error](err); ok != tt.unavailable || ok && public.Category != core.CategoryUnavailable {
				t.Errorf("clients see %v", public)
			}
		})
	}
	e, _ := serve(t, map[string]func(http.ResponseWriter){route: answer(404, `{"code":"index_not_found"}`)})
	if hits, err := e.Search(t.Context(), index, search.Request{Limit: 10}); err != nil || len(hits.Keys) != 0 || !hits.Missing {
		t.Errorf("a missing index: %v, %v", hits, err)
	}
	// A 404 that is not Meilisearch's is a wrong address, not a missing index.
	e, _ = serve(t, map[string]func(http.ResponseWriter){route: answer(404, "not found")})
	if _, err := e.Search(t.Context(), index, search.Request{Limit: 10}); err == nil {
		t.Error("a 404 of another server is no error")
	}
}

func TestNoAnswer(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	_, err := at(t, srv.URL).Search(t.Context(), index, search.Request{Limit: 1})
	if !errors.Is(err, search.ErrUnavailable) || strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("a closed port: %v", err)
	}

	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer slow.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := at(t, slow.URL).Search(ctx, index, search.Request{Limit: 1}); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, search.ErrUnavailable) {
		t.Errorf("the deadline of the caller: %v", err)
	}
	slowly := at(t, slow.URL).(*engine)
	slowly.client.Timeout = 20 * time.Millisecond
	if _, err := slowly.Search(t.Context(), index, search.Request{Limit: 1}); !errors.Is(err, search.ErrUnavailable) {
		t.Errorf("the deadline of the client: %v", err)
	}
}

func TestDeleteIndex(t *testing.T) {
	const route = "/ms/indexes/shop_posts"
	e, got := serve(t, map[string]func(http.ResponseWriter){"GET " + route: answer(404, `{"code":"index_not_found"}`)})
	if existed, err := e.DeleteIndex(t.Context(), "shop_posts"); existed || err != nil || len(*got) != 1 {
		t.Errorf("DeleteIndex of a missing index = %v, %v", existed, err)
	}
	found := map[string]func(http.ResponseWriter){"GET " + route: answer(200, `{"uid":"shop_posts"}`), "DELETE " + route: answer(202, `{"taskUid":1}`)}
	e, _ = serve(t, maps.Clone(found))
	if existed, err := e.DeleteIndex(t.Context(), "shop_posts"); !existed || err != nil {
		t.Errorf("DeleteIndex = %v, %v", existed, err)
	}
}

// A string can't leave its quotes in a filter.
func FuzzFilterValue(f *testing.F) {
	for _, s := range []string{`x" OR "1" = "1`, `\`, `\"`, `"]`, "a\nb", "7"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		filter := filters([]search.Filter{{Column: "a", Value: s}})
		quoted, ok := strings.CutPrefix(filter, `"a" = "`)
		if !ok {
			t.Fatalf("filter %s", filter)
		}
		var read strings.Builder
		for i := 0; i < len(quoted); i++ {
			switch c := quoted[i]; {
			case c == '\\' && i+1 < len(quoted):
				i++
				read.WriteByte(quoted[i])
			case c == '"':
				if i != len(quoted)-1 || read.String() != s {
					t.Fatalf("%q ends at %d of %s", s, i, filter)
				}
				return
			default:
				read.WriteByte(c)
			}
		}
		t.Fatalf("%q is not closed in %s", s, filter)
	})
}

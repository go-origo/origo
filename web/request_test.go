package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
)

func TestBinding(t *testing.T) {
	h := handler(t, fullApp(t, Config{}))
	rec := do(h, "POST", "/items/42?limit=5&wait=1m30s", `{"name":"new","timeout":"2s"}`,
		"Content-Type", "application/json; charset=utf-8", "X-Trace", "abc", "Cookie", "sid=s1; other=2")
	wantStatus(t, rec, 201)
	got := decode(t, rec)
	want := map[string]any{"id": "42", "limit": 5.0, "wait": "1m30s", "name": "new", "timeout": "2s", "trace": "abc", "session": "s1"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	hdr := rec.Header()
	if hdr.Get("Location") != "/items/42" || hdr.Get("ETag") != `"v1"` || hdr.Get("X-Took") != "1m30s" || hdr.Get("X-Region") != "eu" {
		t.Errorf("headers = %v", hdr)
	}
	if !slices.Equal(hdr.Values("X-Tag"), []string{"a", "b"}) {
		t.Errorf("X-Tag = %v", hdr.Values("X-Tag"))
	}
	if _, nilSet := hdr["X-Level"]; nilSet {
		t.Errorf("nil *int header was written")
	}

	rec = do(h, "POST", "/items/7", `{"name":"plain"}`)
	wantStatus(t, rec, 200)
	if _, set := rec.Header()["Etag"]; set {
		t.Errorf("nil *string header was written")
	}
}

func TestBadInput(t *testing.T) {
	h := handler(t, fullApp(t, Config{MaxBodyBytes: 64}))
	for _, tc := range []struct {
		name, target, body string
		header             []string
		status             int
		code               string
	}{
		{"too large", "/items/1", `{"name":"` + strings.Repeat("x", 100) + `"}`, nil, 413, "body_too_large"},
		{"unsupported", "/items/1", `{"name":"x"}`, []string{"Content-Type", "text/plain"}, 415, "unsupported_body"},
		{"json suffix", "/items/1", `{"name":"x"}`, []string{"Content-Type", "application/merge-patch+json"}, 200, ""},
		{"not json", "/items/1", `nope`, nil, 400, "invalid_input"},
		{"unknown field", "/items/1", `{"name":"x","bogus":1}`, nil, 400, "invalid_input"},
		{"bad query", "/items/1?limit=abc", `{"name":"x"}`, nil, 400, "invalid_input"},
		{"bad duration", "/items/1?wait=soon", `{"name":"x"}`, nil, 400, "invalid_input"},
		{"required", "/items/1", `{}`, nil, 400, "invalid_input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(h, "POST", tc.target, tc.body, tc.header...)
			wantStatus(t, rec, tc.status)
			if tc.status == 200 {
				return
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
				t.Errorf("Content-Type = %q", ct)
			}
			if got := decode(t, rec); got["code"] != tc.code || got["status"] != float64(tc.status) {
				t.Errorf("problem = %v", got)
			}
		})
	}
	rec := do(h, "POST", "/items/1", `{}`)
	if fields, _ := decode(t, rec)["errors"].([]any); len(fields) != 1 {
		t.Errorf("errors = %v", decode(t, rec)["errors"])
	}
}

func TestBodyUntouchedWithoutBodyFields(t *testing.T) {
	h := handler(t, fullApp(t, Config{MaxBodyBytes: 16}))
	rec := do(h, "POST", "/ping", strings.Repeat("x", 1000), "Content-Type", "text/plain")
	wantStatus(t, rec, 204)
}

func TestEndpointFlags(t *testing.T) {
	app := fullApp(t, Config{})
	flags := map[string][4]bool{}
	for _, cmd := range app.Commands() {
		e, err := newEndpoint(cmd, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		flags[e.method+" "+e.path] = [4]bool{e.hasPath, e.hasQuery, e.hasBody, e.hasOutside}
		if e.hasBody != (e.bodySet != nil) {
			t.Errorf("%s: body set precompiled = %v", e.path, e.bodySet != nil)
		}
	}
	if got := flags["POST /items/{id}"]; got != [4]bool{true, true, true, true} {
		t.Errorf("items flags = %v", got)
	}
	if got := flags["GET /ping"]; got != [4]bool{} {
		t.Errorf("ping flags = %v", got)
	}
}

func TestScanSingleQueryAndFallback(t *testing.T) {
	cases := []struct {
		rawQuery string
		name     string
	}{
		{"", "limit"},
		{"limit=10", "limit"},
		{"foo=1&limit=25&bar=2", "limit"},
		{"flag=", "flag"},
		{"flag", "flag"},
		{"&&flag=ok&&", "flag"},
		{"tag=a&tag=b", "tag"},
		{"q=hello%20world", "q"},
		{"q=hello+world", "q"},
		{"%6cimit=10", "limit"},
		{"limit=10&%6cimit=20", "limit"},
		{"a=1;b=2", "a"},
		{"limit=10&bad;x=1", "limit"},
		{"limit=%ZZ", "limit"},
		{"other=x%ZZy&limit=7", "limit"},
		{"other=hello%20world&limit=7", "limit"},
	}
	for _, tc := range cases {
		parsed, _ := url.ParseQuery(tc.rawQuery)
		wantVals, wantFound := parsed[tc.name]
		val, found, ok := scanSingleQuery(tc.rawQuery, tc.name)
		if ok {
			if found != wantFound {
				t.Errorf("scanSingleQuery(%q, %q) found=%v, want %v", tc.rawQuery, tc.name, found, wantFound)
				continue
			}
			if found && (len(wantVals) != 1 || val != wantVals[0]) {
				t.Errorf("scanSingleQuery(%q, %q) = %q, want %v", tc.rawQuery, tc.name, val, wantVals)
			}
		}
	}

	// Over 1000 parameters falls back cleanly.
	many := strings.Repeat("a=1&", 1005) + "limit=5"
	if _, _, ok := scanSingleQuery(many, "limit"); ok {
		t.Fatal("expected >1000 params to fall back")
	}

	if allocs := testing.AllocsPerRun(100, func() {
		v, found, ok := scanSingleQuery("foo=bar&limit=42&baz=qux", "limit")
		if !ok || !found || v != "42" {
			t.Fatalf("unexpected result: %q %v %v", v, found, ok)
		}
	}); allocs != 0 {
		t.Fatalf("scanSingleQuery allocs = %v, want 0", allocs)
	}

	type qIn struct {
		Q    string   `json:"q" http:"query=q"`
		Flag *string  `json:"flag" http:"query=flag"`
		Tags []string `json:"tags" http:"query=tag"`
	}
	type qOut struct {
		Q    string   `json:"q"`
		Flag *string  `json:"flag"`
		Tags []string `json:"tags"`
	}
	app, _ := build(t, Config{}, func(app *API) {
		app.HTTP("GET /search").Command(func(_ context.Context, in qIn) (qOut, core.NoErrors) {
			return qOut(in), nil
		})
	})
	h := handler(t, app)

	rec := do(h, http.MethodGet, "/search?q=hello+world%21&flag=&tag=a&tag=b", "")
	wantStatus(t, rec, http.StatusOK)
	got := decode(t, rec)
	if got["q"] != "hello world!" {
		t.Errorf("q = %v, want %q", got["q"], "hello world!")
	}
	if flag, present := got["flag"]; !present || flag != "" {
		t.Errorf("flag = %#v (present=%v), want empty string", flag, present)
	}
	tags, _ := got["tags"].([]any)
	if len(tags) != 2 || tags[0] != "a" || tags[1] != "b" {
		t.Errorf("tags = %v, want [a b]", got["tags"])
	}

	absent := do(h, http.MethodGet, "/search", "")
	wantStatus(t, absent, http.StatusOK)
	absentGot := decode(t, absent)
	if absentGot["flag"] != nil {
		t.Errorf("absent flag = %v, want nil", absentGot["flag"])
	}
}

func TestBodyReadPathsAndLargeBody(t *testing.T) {
	type bodyOnlyIn struct {
		Name string `json:"name"`
	}
	app, _ := build(t, Config{MaxBodyBytes: 384 << 10}, func(app *API) {
		app.WithHTTP(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
			if err := next(ctx); err != nil {
				return err
			}
			return next(ctx) // verify ReadBody/loadBody caches across middleware retries
		}).HTTP("POST /retry").Command(func(_ context.Context, in bodyOnlyIn) (string, core.NoErrors) {
			return in.Name, nil
		})
		app.HTTP("POST /big").Command(func(_ context.Context, in bodyOnlyIn) (int, core.NoErrors) {
			return len(in.Name), nil
		})
	})
	h := handler(t, app)

	rec := do(h, http.MethodPost, "/retry", `{"name":"twice"}`)
	wantStatus(t, rec, http.StatusOK)
	if rec.Body.String() != `"twice"` {
		t.Fatalf("retry body = %s", rec.Body.String())
	}

	// Large body (>256 KiB, <= MaxBodyBytes) with known Content-Length.
	largeName := strings.Repeat("a", 300<<10)
	largePayload := `{"name":"` + largeName + `"}`
	bigRec := do(h, http.MethodPost, "/big", largePayload)
	wantStatus(t, bigRec, http.StatusOK)
	if bigRec.Body.String() != fmt.Sprint(len(largeName)) {
		t.Fatalf("big body len = %s, want %d", bigRec.Body.String(), len(largeName))
	}

	// Large body with unknown Content-Length (-1) still obeys buffer pool cap <= 256 KiB.
	chunkedReq := httptest.NewRequest(http.MethodPost, "/big", io.NopCloser(strings.NewReader(largePayload)))
	chunkedReq.ContentLength = -1
	chunkedReq.Header.Set("Content-Type", "application/json")
	chunkedRec := httptest.NewRecorder()
	h.ServeHTTP(chunkedRec, chunkedReq)
	wantStatus(t, chunkedRec, http.StatusOK)
	if buf := getBuffer(); buf.Cap() > maxPooledBuffer {
		putBuffer(buf)
		t.Fatalf("pooled buffer exceeded 256 KiB cap: %d", buf.Cap())
	} else {
		putBuffer(buf)
	}

	// Oversized body (> MaxBodyBytes) with matching Content-Length returns 413 without OOM.
	tooBigPayload := `{"name":"` + strings.Repeat("b", 400<<10) + `"}`
	tooBigRec := do(h, http.MethodPost, "/big", tooBigPayload)
	wantStatus(t, tooBigRec, http.StatusRequestEntityTooLarge)
	if p := decode(t, tooBigRec); p["code"] != "body_too_large" {
		t.Fatalf("problem = %v", p)
	}

	// Oversized body with unknown Content-Length (-1) also returns 413 via limitedBodyReader.
	chunkedBigReq := httptest.NewRequest(http.MethodPost, "/big", io.NopCloser(strings.NewReader(tooBigPayload)))
	chunkedBigReq.ContentLength = -1
	chunkedBigReq.Header.Set("Content-Type", "application/json")
	chunkedBigRec := httptest.NewRecorder()
	h.ServeHTTP(chunkedBigRec, chunkedBigReq)
	wantStatus(t, chunkedBigRec, http.StatusRequestEntityTooLarge)
	if p := decode(t, chunkedBigRec); p["code"] != "body_too_large" {
		t.Fatalf("chunked oversized problem = %v", p)
	}
}

func TestScanSingleQueryAndCleanPath(t *testing.T) {
	for _, tc := range []struct {
		raw, name, want string
		found, ok       bool
	}{
		{"", "a", "", false, true},
		{"a=1&b=2", "a", "1", true, true},
		{"a=1&b=2", "b", "2", true, true},
		{"a=1&b=2", "c", "", false, true},
		{"a=1=2&&b=", "a", "1=2", true, true},
		{"a=1&b=2&", "b", "2", true, true},
		{"a=1&a=2", "a", "", false, false},
		{"a=1;b=2", "a", "", false, false},
		{"a=1&b=2;3", "a", "", false, false},
		{"a=1%202", "a", "", false, false},
		{"a=1+2", "a", "", false, false},
		{"a=1&b=2%203", "a", "1", true, true},
		{"a%20=1&b=2", "b", "", false, false},
		{"a+b=1&b=2", "b", "", false, false},
		{strings.Repeat("x=1&", 1001) + "a=2", "a", "", false, false},
	} {
		val, found, ok := scanSingleQuery(tc.raw, tc.name)
		if val != tc.want || found != tc.found || ok != tc.ok {
			t.Errorf("scanSingleQuery(%q, %q) = (%q, %t, %t), want (%q, %t, %t)",
				tc.raw, tc.name, val, found, ok, tc.want, tc.found, tc.ok)
		}
	}
	for _, tc := range []struct {
		p    string
		want bool
	}{
		{"", false},
		{"a", false},
		{"/", true},
		{"/a/b.json", true},
		{"//a", false},
		{"/a//b", false},
		{"/.", false},
		{"/a/..", false},
		{"/a/.hidden", false},
		{"/a%20b", false},
	} {
		if got := isCleanPath(tc.p); got != tc.want {
			t.Errorf("isCleanPath(%q) = %t, want %t", tc.p, got, tc.want)
		}
	}
}

func TestDuplicateOutsideValues(t *testing.T) {
	type input struct {
		Token   string `http:"header=X-Token"`
		Session string `http:"cookie=session"`
	}
	app, _ := build(t, Config{}, func(app *API) {
		app.HTTP("GET /auth").Command(func(_ context.Context, in input) (string, core.NoErrors) {
			return in.Token + ":" + in.Session, nil
		})
	})
	h := handler(t, app)
	rec := do(h, "GET", "/auth", "", "X-Token", "one", "Cookie", "session=one")
	wantStatus(t, rec, http.StatusOK)
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}
	for name, headers := range map[string][]string{
		"header": {"X-Token", "one", "X-Token", "two"},
		"cookie": {"Cookie", "session=one; session=two"},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/auth", nil)
			for i := 0; i < len(headers); i += 2 {
				req.Header.Add(headers[i], headers[i+1])
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			wantStatus(t, rec, http.StatusBadRequest)
			if got := decode(t, rec)["code"]; got != "invalid_input" {
				t.Fatalf("error code = %v", got)
			}
		})
	}
}

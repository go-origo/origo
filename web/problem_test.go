package web

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

func TestErrors(t *testing.T) {
	h := handler(t, fullApp(t, Config{}))
	for _, tc := range []struct {
		mode   string
		status int
		code   string
		detail string
	}{
		{"missing", 404, "not_there", "not there"},
		{"limit", 429, "too_many", "too many"},
		{"credit", 402, "no_credit", "no credit left"},
		{"other", 500, "internal", "internal error"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			rec := do(h, "GET", "/fail?mode="+tc.mode, "")
			wantStatus(t, rec, tc.status)
			if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
				t.Errorf("Content-Type = %q", ct)
			}
			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q", got)
			}
			got := decode(t, rec)
			if got["code"] != tc.code || got["detail"] != tc.detail || got["title"] != http.StatusText(tc.status) {
				t.Errorf("problem = %v", got)
			}
			if tc.mode == "limit" {
				if rec.Header().Get("Retry-After") != "7" || got["max"] != 10.0 || got["cooldown"] != "5s" {
					t.Errorf("limit = %v %v", rec.Header(), got)
				}
			}
			if strings.Contains(rec.Body.String(), "secret") {
				t.Errorf("leaked: %s", rec.Body)
			}
		})
	}
}

func TestBuiltinErrorIgnoresCustomErrStatus(t *testing.T) {
	app, _ := build(t, Config{}, func(app *API) {
		app.HTTP("GET /check").Command(gone)
	})
	e, err := newEndpoint(app.Commands()[0], 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	e.errStatus["invalid_input"] = http.StatusTeapot
	rec := httptest.NewRecorder()
	e.writeError(t.Context(), rec, core.ValidationErrors(core.FieldError{Field: "x", Message: "bad"}))
	wantStatus(t, rec, http.StatusBadRequest)
}

func TestAnswerError(t *testing.T) {
	step := core.AnswerError(channel.Key{}, core.CategoryUnauthenticated, "code_required", "A code is required.", `{"code":true}`)
	app, _ := build(t, Config{}, func(app *API) {
		app.HTTP("POST /login").Command(func(ctx context.Context, _ core.NoInput) (string, core.NoErrors) {
			core.SetResponseHeader(ctx, "X-Step", "2")
			return "", step
		})
	})
	rec := do(handler(t, app), "POST", "/login", "")
	wantStatus(t, rec, http.StatusOK)
	if rec.Body.String() != `{"code":true}` || rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("X-Step") != "2" {
		t.Errorf("%v %s", rec.Header(), rec.Body)
	}
}

func TestUnroutedProblems(t *testing.T) {
	m := &mockMount{"/mcp", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "mounted says no", http.StatusMethodNotAllowed)
	})}
	app, _ := build(t, Config{}, func(app *API) {
		app.HTTP("GET /ping").Command(ok)
		app.HTTP("POST /ping").Command(ok)
		app.HTTP("GET /raw").Handler(http.NotFoundHandler())
	}, m)
	h := handler(t, app)

	for _, tc := range []struct {
		method, path string
		status       int
		code, allow  string
	}{
		{"GET", "/nope", 404, "not_found", ""},
		{"DELETE", "/ping", 405, "method_not_allowed", "GET, HEAD, POST"},
	} {
		rec := do(h, tc.method, tc.path, "")
		wantStatus(t, rec, tc.status)
		if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
			t.Errorf("%s %s: Content-Type = %q", tc.method, tc.path, ct)
		}
		if p := decode(t, rec); p["code"] != tc.code || p["status"] != float64(tc.status) || p["title"] != http.StatusText(tc.status) {
			t.Errorf("%s %s: problem = %v", tc.method, tc.path, p)
		}
		if got := rec.Header().Get("Allow"); got != tc.allow {
			t.Errorf("%s %s: Allow = %q, want %q", tc.method, tc.path, got, tc.allow)
		}
	}

	head := do(h, "HEAD", "/nope", "")
	wantStatus(t, head, 404)
	if head.Body.Len() != 0 || head.Header().Get("Content-Type") != "application/problem+json" {
		t.Errorf("HEAD 404 = %q %q, want a problem type and no body", head.Header().Get("Content-Type"), head.Body)
	}
	wantStatus(t, do(h, "HEAD", "/ping", ""), 200)

	for _, target := range []string{"/ping", "/nope"} { // the mux redirects either way, matched or not
		redirect := do(h, "GET", "/a/.."+target, "")
		if redirect.Code/100 != 3 || redirect.Header().Get("Location") != target {
			t.Errorf("cleaned %s = %d %q, want a redirect", target, redirect.Code, redirect.Header().Get("Location"))
		}
	}

	// What a route, raw Handler or mounted channel writes is theirs.
	for _, path := range []string{"/raw", "/mcp"} {
		rec := do(h, "GET", path, "")
		if strings.Contains(rec.Header().Get("Content-Type"), "problem") {
			t.Errorf("GET %s was rewritten: %d %q", path, rec.Code, rec.Body)
		}
	}
}

func TestUnroutedProblemsPassMiddleware(t *testing.T) {
	var seen []string
	mw := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen = append(seen, r.URL.Path)
			w.Header().Set("X-MW", "1")
			next.ServeHTTP(w, r)
		})
	}
	app, _ := build(t, Config{Middleware: []func(http.Handler) http.Handler{mw}}, func(app *API) { app.HTTP("GET /ping").Command(ok) })
	rec := do(handler(t, app), "GET", "/nope", "")
	wantStatus(t, rec, 404)
	if rec.Header().Get("X-MW") != "1" || !slices.Equal(seen, []string{"/nope"}) {
		t.Errorf("middleware did not see the 404: %v %v", seen, rec.Header())
	}
}

type (
	fastProblemErr struct {
		core.NotFound[fastProblemErr]
		Item  string `json:"item"`
		Count int    `json:"count"`
		Size  uint   `json:"size"`
		Flag  bool   `json:"flag"`
	}
	slowProblemErr struct {
		core.NotFound[slowProblemErr]
		Tags []string `json:"tags"`
	}
)

func encodeProblemRef(t *testing.T, status int, code, detail string, pub *core.Error, data bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := jsontext.NewEncoder(&buf, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		t.Fatal(err)
	}
	if err := writeProblemField(enc, "title", jsontext.String(http.StatusText(status))); err != nil {
		t.Fatal(err)
	}
	if err := writeProblemField(enc, "status", jsontext.Int(int64(status))); err != nil {
		t.Fatal(err)
	}
	if err := writeProblemField(enc, "code", jsontext.String(code)); err != nil {
		t.Fatal(err)
	}
	if err := writeProblemField(enc, "detail", jsontext.String(detail)); err != nil {
		t.Fatal(err)
	}
	if pub != nil && len(pub.Fields) > 0 {
		if err := enc.WriteToken(jsontext.String("errors")); err != nil {
			t.Fatal(err)
		}
		if err := channel.MarshalJSONEncode(enc, pub.Fields); err != nil {
			t.Fatal(err)
		}
	}
	if pub != nil && data {
		if err := pub.WriteBody(enc); err != nil {
			t.Fatal(err)
		}
	}
	if err := enc.WriteToken(jsontext.EndObject); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestEncodeProblemFastMatchesEncoder(t *testing.T) {
	app, _ := build(t, Config{}, func(app *API) {
		app.HTTP("GET /fast").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[fastProblemErr]) {
			return core.NoOutput{}, fastProblemErr{
				Item:  "a\"b\\c\n\r\t\b\f\x00\x1f<>&\u2028café\xff🚀",
				Count: -42,
				Size:  99,
				Flag:  true,
			}
		})
		app.HTTP("GET /slow").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[slowProblemErr]) {
			return core.NoOutput{}, slowProblemErr{Tags: []string{"x", "y"}}
		})
	})
	cmds := app.Commands()
	_, errFast := cmds[0].Run(channel.Key{}, context.Background(), "http", channel.Request{})
	pubFast, ok := errors.AsType[*core.Error](errFast)
	if !ok {
		t.Fatalf("expected *core.Error, got %T", errFast)
	}
	_, errSlow := cmds[1].Run(channel.Key{}, context.Background(), "http", channel.Request{})
	pubSlow, ok := errors.AsType[*core.Error](errSlow)
	if !ok {
		t.Fatalf("expected *core.Error, got %T", errSlow)
	}

	for _, tc := range []struct {
		name   string
		status int
		code   string
		detail string
		pub    *core.Error
		data   bool
		fast   bool
	}{
		{"plain", http.StatusNotFound, "not_found", "no route matches", nil, false, true},
		{"special_chars", http.StatusBadRequest, "bad_code", `quote " slash \ ctrl ` + "\x00\x01\b\f\n\r\t\x1f" + ` html <>& js ` + "\u2028\u2029", nil, false, true},
		{"unicode_and_invalid_utf8", http.StatusUnprocessableEntity, "utf8_err", "café 日本語 🚀 bad:\xff\xfe\x80", nil, false, true},
		{"primitive_body", http.StatusNotFound, pubFast.Code, pubFast.Message, pubFast, true, true},
		{"primitive_body_no_data", http.StatusNotFound, pubFast.Code, pubFast.Message, pubFast, false, true},
		{"validation_fields_fallback", http.StatusBadRequest, "invalid_input", "the input is not valid", core.ChannelError(channel.Key{}, core.CategoryInvalid, "invalid_input", "the input is not valid", core.FieldError{Field: "name", Message: "is required"}), true, false},
		{"slice_body_fallback", http.StatusNotFound, pubSlow.Code, pubSlow.Message, pubSlow, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fastBuf bytes.Buffer
			gotFast := encodeProblemFast(&fastBuf, tc.status, tc.code, tc.detail, tc.pub, tc.data)
			if gotFast != tc.fast {
				t.Fatalf("encodeProblemFast = %t, want %t", gotFast, tc.fast)
			}
			want := encodeProblemRef(t, tc.status, tc.code, tc.detail, tc.pub, tc.data)
			if tc.fast {
				if !bytes.Equal(fastBuf.Bytes(), want) {
					t.Fatalf("fast = %q\nwant = %q", fastBuf.Bytes(), want)
				}
			}
			var encBuf bytes.Buffer
			if err := encodeProblem(&encBuf, tc.status, tc.code, tc.detail, tc.pub, tc.data); err != nil {
				t.Fatalf("encodeProblem: %v", err)
			}
			if !bytes.Equal(encBuf.Bytes(), want) {
				t.Fatalf("encodeProblem = %q\nwant          = %q", encBuf.Bytes(), want)
			}
		})
	}
}

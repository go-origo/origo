package web_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/web"
)

type rhAuthErr struct {
	core.Unauthenticated[rhAuthErr]
}

type rhNotFoundErr struct {
	core.NotFound[rhNotFoundErr]
	Resource string `http:"header=X-Resource"`
	ID       string `json:"id"`
}

func doReq(h http.Handler, method, target, body string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeProblem(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("body %q is not JSON: %v", rec.Body.String(), err)
	}
	return m
}

func TestResponseHeaderSuccess200And201(t *testing.T) {
	type in struct {
		Dep    string `ext:"user"`
		Create bool   `json:"create" http:"query=create"`
	}
	type out struct {
		Status int  `http:"status=200,201"`
		OK     bool `result:"*"`
	}

	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
	app.Resolver("user", func(ctx context.Context, _ core.NoInput) (string, core.NoErrors) {
		core.SetResponseHeader(ctx, "X-User", "alice")
		return "alice", nil
	})
	app.With(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		core.SetResponseHeader(ctx, "X-Trace", "outer")
		core.AddResponseHeader(ctx, "X-Hop", "1")
		return next(ctx)
	}).WithHTTP(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		core.SetResponseHeader(ctx, "X-Trace", "inner")
		core.AddResponseHeader(ctx, "X-Hop", "2")
		err := next(ctx)
		core.SetResponseHeader(ctx, "X-Post-Next", "done")
		return err
	}).HTTP("POST /items").Command(func(ctx context.Context, req in) (out, core.NoErrors) {
		core.AddResponseHeader(ctx, "X-Hop", "3")
		status := http.StatusOK
		if req.Create {
			status = http.StatusCreated
		}
		return out{Status: status, OK: true}, nil
	})

	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		target string
		status int
	}{
		{"ok", "/items", http.StatusOK},
		{"created", "/items?create=true", http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := doReq(h, http.MethodPost, tc.target, `{}`)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.status, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Type"); got != "application/json" {
				t.Fatalf("Content-Type = %q, want application/json", got)
			}
			if got := rec.Header().Get("X-Trace"); got != "inner" {
				t.Fatalf("X-Trace = %q, want inner", got)
			}
			if got := rec.Header().Get("X-User"); got != "alice" {
				t.Fatalf("X-User = %q, want alice", got)
			}
			if got := rec.Header().Get("X-Post-Next"); got != "done" {
				t.Fatalf("X-Post-Next = %q, want done", got)
			}
			if got := rec.Header().Values("X-Hop"); !slices.Equal(got, []string{"1", "2", "3"}) {
				t.Fatalf("X-Hop = %v, want [1 2 3]", got)
			}
		})
	}
}

func TestResponseHeaderOverridePrecedence(t *testing.T) {
	type jsonPayload struct {
		OK bool `json:"ok"`
	}
	type jsonOut struct {
		Version string      `http:"header=X-Version"`
		Single  string      `http:"header=X-Single"`
		Item    jsonPayload `result:"*"`
	}
	type rawOut struct {
		Type string `http:"header=Content-Type"`
		Body string `result:"*"`
	}

	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
	mw := app.WithHTTP(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		core.SetResponseHeader(ctx, "X-Version", "mw-v1")
		core.AddResponseHeader(ctx, "X-Single", "mw-a")
		core.AddResponseHeader(ctx, "X-Single", "mw-b")
		core.SetResponseHeader(ctx, "Content-Type", "text/plain")
		core.SetResponseHeader(ctx, "X-Only-MW", "kept")
		return next(ctx)
	}).Branch()

	mw.HTTP("GET /json").Command(func(context.Context, core.NoInput) (jsonOut, core.NoErrors) {
		return jsonOut{
			Version: "cmd-v2",
			Single:  "cmd-only",
			Item:    jsonPayload{OK: true},
		}, nil
	})
	mw.HTTP("GET /csv").Command(func(context.Context, core.NoInput) (rawOut, core.NoErrors) {
		return rawOut{Type: "text/csv; charset=utf-8", Body: "a,b\n1,2"}, nil
	})
	mw.HTTP("DELETE /empty").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	})

	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}

	rec := doReq(h, http.MethodGet, "/json", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /json status = %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("JSON Content-Type = %q, want application/json", got)
	}
	if got := rec.Header().Get("X-Version"); got != "cmd-v2" {
		t.Fatalf("X-Version = %q, want cmd-v2", got)
	}
	if got := rec.Header().Values("X-Single"); !slices.Equal(got, []string{"cmd-only"}) {
		t.Fatalf("X-Single = %v, want [cmd-only]", got)
	}
	if got := rec.Header().Get("X-Only-MW"); got != "kept" {
		t.Fatalf("X-Only-MW = %q, want kept", got)
	}

	csvRec := doReq(h, http.MethodGet, "/csv", "")
	if csvRec.Code != http.StatusOK {
		t.Fatalf("GET /csv status = %d", csvRec.Code)
	}
	if got := csvRec.Header().Get("Content-Type"); got != "text/csv; charset=utf-8" {
		t.Fatalf("CSV Content-Type = %q, want text/csv; charset=utf-8", got)
	}
	if got := csvRec.Header().Get("X-Only-MW"); got != "kept" {
		t.Fatalf("X-Only-MW = %q, want kept", got)
	}

	emptyRec := doReq(h, http.MethodDelete, "/empty", "")
	if emptyRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /empty status = %d, want 204", emptyRec.Code)
	}
	if got := emptyRec.Header().Get("X-Only-MW"); got != "kept" {
		t.Fatalf("X-Only-MW = %q, want kept", got)
	}
}

func TestResponseHeaderOnDeclaredErrors401And404(t *testing.T) {
	type authIn struct {
		Token string `http:"header=Authorization"`
	}

	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
	authed := app.WithHTTP(func(ctx context.Context, in authIn, next core.Next) core.Err[rhAuthErr] {
		core.SetResponseHeader(ctx, "Content-Type", "text/plain")
		core.AddResponseHeader(ctx, "X-Err-List", "mw")
		if in.Token == "" {
			core.SetResponseHeader(ctx, "WWW-Authenticate", `Bearer realm="api"`)
			return rhAuthErr{}
		}
		core.SetResponseHeader(ctx, "X-Resource", "from-mw")
		return next(ctx)
	}).Branch()

	authed.HTTP("GET /things/{id}").Command(func(ctx context.Context, _ struct {
		ID string `json:"id"`
	}) (string, core.Err[rhNotFoundErr]) {
		core.AddResponseHeader(ctx, "X-Err-List", "cmd")
		return "", rhNotFoundErr{Resource: "from-err", ID: "missing"}
	})

	authed.HTTP("GET /bad-json").Command(func(ctx context.Context, _ core.NoInput) (float64, core.NoErrors) {
		core.AddResponseHeader(ctx, "X-Once", "v1")
		return math.NaN(), nil
	})

	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}

	rec401 := doReq(h, http.MethodGet, "/things/42", "")
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec401.Code)
	}
	if got := rec401.Header().Get("Content-Type"); got != "application/problem+json" {
		t.Fatalf("401 Content-Type = %q, want application/problem+json", got)
	}
	if got := rec401.Header().Get("WWW-Authenticate"); got != `Bearer realm="api"` {
		t.Fatalf("WWW-Authenticate = %q", got)
	}
	if got := rec401.Header().Values("X-Err-List"); !slices.Equal(got, []string{"mw"}) {
		t.Fatalf("401 X-Err-List = %v", got)
	}
	if p := decodeProblem(t, rec401); p["code"] != "rh_auth_err" {
		t.Fatalf("401 problem = %v", p)
	}

	rec404 := doReq(h, http.MethodGet, "/things/42", "", "Authorization", "Bearer ok")
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec404.Code)
	}
	if got := rec404.Header().Get("Content-Type"); got != "application/problem+json" {
		t.Fatalf("404 Content-Type = %q, want application/problem+json", got)
	}
	if got := rec404.Header().Get("X-Resource"); got != "from-err" {
		t.Fatalf("X-Resource = %q, want from-err", got)
	}
	if got := rec404.Header().Values("X-Err-List"); !slices.Equal(got, []string{"mw", "cmd"}) {
		t.Fatalf("404 X-Err-List = %v, want [mw cmd]", got)
	}
	if p := decodeProblem(t, rec404); p["code"] != "rh_not_found_err" || p["id"] != "missing" {
		t.Fatalf("404 problem = %v", p)
	}

	rec500 := doReq(h, http.MethodGet, "/bad-json", "", "Authorization", "Bearer ok")
	if rec500.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec500.Code)
	}
	if got := rec500.Header().Get("Content-Type"); got != "application/problem+json" {
		t.Fatalf("500 Content-Type = %q, want application/problem+json", got)
	}
	if got := rec500.Header().Values("X-Once"); !slices.Equal(got, []string{"v1"}) {
		t.Fatalf("X-Once duplicated across reply/writeError: %v", got)
	}
}

func TestResponseHeaderOnRawHandler(t *testing.T) {
	type authIn struct {
		Deny string `http:"header=X-Deny"`
	}

	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
	app.WithHTTP(func(ctx context.Context, in authIn, next core.Next) core.Err[rhAuthErr] {
		core.SetResponseHeader(ctx, "X-MW", "ok")
		core.AddResponseHeader(ctx, "X-Multi", "a")
		core.AddResponseHeader(ctx, "X-Multi", "b")
		core.SetResponseHeader(ctx, "X-Override", "from-mw")
		if in.Deny != "" {
			core.SetResponseHeader(ctx, "WWW-Authenticate", "Bearer")
			return rhAuthErr{}
		}
		return next(ctx)
	}).HTTP("GET /raw").Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Override", "from-raw")
		w.Header().Add("X-Multi", "c")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("raw-ok"))
	}))

	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}

	rec := doReq(h, http.MethodGet, "/raw", "")
	if rec.Code != http.StatusAccepted || rec.Body.String() != "raw-ok" {
		t.Fatalf("raw response = %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-MW"); got != "ok" {
		t.Fatalf("X-MW = %q, want ok", got)
	}
	if got := rec.Header().Get("X-Override"); got != "from-raw" {
		t.Fatalf("X-Override = %q, want from-raw", got)
	}
	if got := rec.Header().Values("X-Multi"); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("X-Multi = %v, want [a b c]", got)
	}

	denied := doReq(h, http.MethodGet, "/raw", "", "X-Deny", "yes")
	if denied.Code != http.StatusUnauthorized {
		t.Fatalf("denied status = %d, want 401", denied.Code)
	}
	if got := denied.Header().Get("WWW-Authenticate"); got != "Bearer" {
		t.Fatalf("WWW-Authenticate = %q, want Bearer", got)
	}
	if got := denied.Header().Get("X-MW"); got != "ok" {
		t.Fatalf("X-MW = %q, want ok", got)
	}
}

func TestResponseHeaderInvalidAndCRLFIgnoredSafely(t *testing.T) {
	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
	app.WithHTTP(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		core.SetResponseHeader(ctx, "Bad\r\nName", "val")
		core.AddResponseHeader(ctx, "Bad Name", "val")
		core.SetResponseHeader(ctx, "X-Evil", "ok\r\nEvil: injected")
		return next(ctx)
	}).HTTP("GET /safe").Command(func(ctx context.Context, _ core.NoInput) (string, core.NoErrors) {
		for _, badName := range []string{"", " ", "X:Colon", "X\nLF", "X\x00Null", "\tTab"} {
			core.SetResponseHeader(ctx, badName, "1")
			core.AddResponseHeader(ctx, badName, "1")
		}
		for _, badVal := range []string{"a\rb", "a\nb", "a\r\nb", "a\x00b", "a\x7fb", "a\u0085b", "a\u2028b", "a\u2029b"} {
			core.SetResponseHeader(ctx, "X-Rejected", badVal)
			core.AddResponseHeader(ctx, "X-Rejected", badVal)
		}
		core.SetResponseHeader(ctx, "X-Valid", "good\tvalue")
		return "ok", nil
	})

	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	rec := doReq(h, http.MethodGet, "/safe", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("X-Valid"); got != "good\tvalue" {
		t.Fatalf("X-Valid = %q, want good\\tvalue", got)
	}
	for _, unexpected := range []string{"Evil", "X-Evil", "X-Rejected", "Bad", "X:Colon"} {
		if _, ok := rec.Header()[unexpected]; ok {
			t.Fatalf("unexpected header %q present in %v", unexpected, rec.Header())
		}
	}
}

func TestResponseHeaderConcurrentSafety(t *testing.T) {
	type in struct {
		ID string `json:"id" http:"path=id"`
	}

	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
	mw := app.WithHTTP(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		core.SetResponseHeader(ctx, "X-Layer", "mw")
		return next(ctx)
	}).Branch()

	mw.HTTP("GET /conc/{id}").Command(func(ctx context.Context, req in) (string, core.NoErrors) {
		var wg sync.WaitGroup
		for _, tag := range []string{"a", "b"} {
			wg.Go(func() {
				core.AddResponseHeader(ctx, "X-Conc", req.ID+":"+tag)
			})
		}
		wg.Wait()
		core.SetResponseHeader(ctx, "X-Req-ID", req.ID)
		return req.ID, nil
	})

	mw.HTTP("GET /raw-conc/{id}").Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Raw-ID", r.PathValue("id"))
		w.WriteHeader(http.StatusOK)
	}))

	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}

	const workers = 16
	const iters = 15
	var wg sync.WaitGroup
	errs := make(chan string, workers*iters*2)
	for g := range workers {
		wg.Go(func() {
			for i := range iters {
				id := string(rune('a'+g)) + string(rune('0'+i%10))
				rec := doReq(h, http.MethodGet, "/conc/"+id, "")
				if rec.Code != http.StatusOK || rec.Header().Get("X-Req-ID") != id || rec.Header().Get("X-Layer") != "mw" {
					errs <- "typed mismatch"
					return
				}
				vals := slices.Clone(rec.Header().Values("X-Conc"))
				slices.Sort(vals)
				if !slices.Equal(vals, []string{id + ":a", id + ":b"}) {
					errs <- "concurrent X-Conc mismatch"
					return
				}
				rawRec := doReq(h, http.MethodGet, "/raw-conc/"+id, "")
				if rawRec.Code != http.StatusOK || rawRec.Header().Get("X-Raw-ID") != id || rawRec.Header().Get("X-Layer") != "mw" {
					errs <- "raw mismatch"
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
}

type rhLimited struct {
	core.Limited[rhLimited]
	RetryAfter int `http:"header=Retry-After"`
}

// SetResponseHeader applies to 4xx and 5xx replies too, but a header the error declares wins.
func TestResponseHeaderOnErrorReplies(t *testing.T) {
	type modeIn struct {
		Mode string `json:"mode" http:"query=mode"`
		N    int    `json:"n" http:"query=n"`
	}
	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
	app.With(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		core.SetResponseHeader(ctx, "X-Request-Id", "r-1")
		core.SetResponseHeader(ctx, "Retry-After", "999")
		return next(ctx)
	}).HTTP("GET /work").Command(func(_ context.Context, in modeIn) (string, core.Err[rhLimited]) {
		switch in.Mode {
		case "limited":
			return "", rhLimited{RetryAfter: 60}
		case "broken":
			return "", errors.New("private failure")
		}
		return "ok", nil
	})
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mode       string
		status     int
		retryAfter string
	}{
		{"", http.StatusOK, "999"},
		{"limited", http.StatusTooManyRequests, "60"},
		{"broken", http.StatusInternalServerError, "999"},
		{"&n=abc", http.StatusBadRequest, "999"},
	} {
		rec := doReq(h, http.MethodGet, "/work?mode="+tc.mode, "")
		if rec.Code != tc.status {
			t.Fatalf("mode %q: status = %d, want %d", tc.mode, rec.Code, tc.status)
		}
		if got := rec.Header().Get("X-Request-Id"); got != "r-1" {
			t.Errorf("mode %q: X-Request-Id = %q", tc.mode, got)
		}
		if got := rec.Header().Values("Retry-After"); !slices.Equal(got, []string{tc.retryAfter}) {
			t.Errorf("mode %q: Retry-After = %v, want [%s]", tc.mode, got, tc.retryAfter)
		}
	}
}

// Zero scalars are left out of headers unless the field is a pointer.
func TestResponseHeaderPointerZero(t *testing.T) {
	type out struct {
		Count    int    `http:"header=X-Count"`
		CountPtr *int   `http:"header=X-Count-Ptr"`
		Flag     bool   `http:"header=X-Flag"`
		FlagPtr  *bool  `http:"header=X-Flag-Ptr"`
		Unset    *int   `http:"header=X-Unset"`
		Body     string `result:"*"`
	}
	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
	app.HTTP("GET /zero").Command(func(context.Context, core.NoInput) (out, core.NoErrors) {
		zero, no := 0, false
		return out{CountPtr: &zero, FlagPtr: &no, Body: "ok"}, nil
	})
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	rec := doReq(h, http.MethodGet, "/zero", "")
	for name, want := range map[string]string{"X-Count": "", "X-Flag": "", "X-Unset": "", "X-Count-Ptr": "0", "X-Flag-Ptr": "false"} {
		if got := rec.Header().Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

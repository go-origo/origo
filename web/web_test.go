package web

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/openapi"
)

type API struct{ core.Core[API] }

type itemIn struct {
	ID      string        `json:"id"`
	Limit   int           `json:"limit" http:"query=limit"`
	Wait    time.Duration `json:"wait" http:"query=wait"`
	Name    string        `json:"name" validate:"required"`
	Timeout time.Duration `json:"timeout"`
	Trace   string        `http:"header=X-Trace"`
	Session string        `http:"cookie=sid"`
}

type item struct {
	ID      string        `json:"id"`
	Limit   int           `json:"limit"`
	Wait    time.Duration `json:"wait"`
	Name    string        `json:"name"`
	Timeout time.Duration `json:"timeout"`
	Trace   string        `json:"trace"`
	Session string        `json:"session"`
}

type itemOut struct {
	Status   int           `http:"status=200,201"`
	Location string        `http:"header=Location"`
	Tags     []string      `http:"header=X-Tag"`
	Etag     *string       `http:"header=ETag"`
	Level    *int          `http:"header=X-Level"`
	Took     time.Duration `http:"header=X-Took"`
	Region   string        `http:"header=X-Region" default:"eu"`
	Item     item          `result:"*"`
}

func createItem(_ context.Context, in itemIn) (itemOut, core.NoErrors) {
	out := itemOut{
		Location: "/items/" + in.ID, Tags: []string{"a", "b"}, Took: 90 * time.Second,
		Item: item(in),
	}
	if in.Name == "new" {
		out.Status = 201
		tag := `"v1"`
		out.Etag = &tag
	}
	return out, nil
}

type rawOut struct {
	Type string `http:"header=Content-Type" default:"image/png"`
	Data []byte `result:"*"`
}

type textOut struct {
	Type string `http:"header=Content-Type"`
	Text string `result:"*"`
}

type cookieOut struct {
	One    http.Cookie    `http:"header=Set-Cookie"`
	Ptr    *http.Cookie   `http:"header=Set-Cookie"`
	Nil    *http.Cookie   `http:"header=Set-Cookie"`
	List   []http.Cookie  `http:"header=Set-Cookie"`
	PtrLst []*http.Cookie `http:"header=Set-Cookie"`
}

type NotThere struct{ core.NotFound[NotThere] }

type TooMany struct {
	core.Limited[TooMany]
	RetryAfter int           `http:"header=Retry-After"`
	Max        int           `json:"max"`
	Cooldown   time.Duration `json:"cooldown"`
}

type NoCredit struct {
	core.Forbidden[NoCredit] `http:"status=402" message:"no credit left"`
}

type Gone struct {
	core.NotFound[Gone]
	ID string `json:"id"`
}

type modeIn struct {
	Mode string `json:"mode"`
}

func fail(_ context.Context, in modeIn) (core.NoOutput, core.Err3[NotThere, TooMany, NoCredit]) {
	switch in.Mode {
	case "missing":
		return core.NoOutput{}, NotThere{}
	case "limit":
		return core.NoOutput{}, TooMany{RetryAfter: 7, Max: 10, Cooldown: 5 * time.Second}
	case "credit":
		return core.NoOutput{}, NoCredit{}
	case "other":
		return core.NoOutput{}, errors.New("secret detail")
	}
	return core.NoOutput{}, nil
}

func gone(context.Context, core.NoInput) (core.NoOutput, core.Err2[NotThere, Gone]) {
	return core.NoOutput{}, Gone{ID: "7"}
}

type pathX struct {
	X string `json:"x"`
}
type pathY struct {
	Y string `json:"y"`
}

func ok(context.Context, core.NoInput) (string, core.NoErrors) { return "ok", nil }

func build(t *testing.T, cfg Config, setup func(*API), extra ...core.Channel) (*API, *Server) {
	t.Helper()
	srv := New(cfg)
	app := core.New(API{}, append([]core.Channel{srv}, extra...)...)
	setup(app)
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	return app, srv
}

func handler(t *testing.T, app *API) http.Handler {
	t.Helper()
	h, err := Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func do(h http.Handler, method, target, body string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("body %q is not JSON: %v", rec.Body.String(), err)
	}
	return m
}

func wantStatus(t *testing.T, rec *httptest.ResponseRecorder, status int) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, status, rec.Body)
	}
}

func fullApp(t *testing.T, cfg Config) *API {
	app, _ := build(t, cfg, func(app *API) {
		app.HTTP("POST /items/{id}").Command(createItem)
		app.HTTP("GET /raw/bytes").Command(func(context.Context, core.NoInput) (rawOut, core.NoErrors) {
			return rawOut{Data: []byte{0x89, 'P', 'N', 'G'}}, nil
		})
		app.HTTP("GET /raw/text").Command(func(context.Context, core.NoInput) (textOut, core.NoErrors) {
			return textOut{Type: "text/csv", Text: "a,b\n1,2"}, nil
		})
		app.HTTP("GET /cookies").Command(func(context.Context, core.NoInput) (cookieOut, core.NoErrors) {
			return cookieOut{
				One:    http.Cookie{Name: "one", Value: "1"},
				Ptr:    &http.Cookie{Name: "ptr", Value: "2"},
				List:   []http.Cookie{{Name: "l1", Value: "3"}, {Value: "nameless"}},
				PtrLst: []*http.Cookie{{Name: "p1", Value: "4"}, nil},
			}, nil
		})
		app.HTTP("GET /fail").Command(fail)
		app.HTTP("GET /gone").Command(gone)
		app.HTTP("GET /files/").Command(ok)
		app.HTTP("GET /ping").Command(ok)
		app.HTTP("POST /ping").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
	})
	return app
}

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

func TestRawResponses(t *testing.T) {
	h := handler(t, fullApp(t, Config{}))
	rec := do(h, "GET", "/raw/bytes", "")
	wantStatus(t, rec, 200)
	if rec.Header().Get("Content-Type") != "image/png" || rec.Body.String() != "\x89PNG" {
		t.Errorf("bytes: %q %q", rec.Header().Get("Content-Type"), rec.Body)
	}
	rec = do(h, "GET", "/raw/text", "")
	if rec.Header().Get("Content-Type") != "text/csv" || rec.Body.String() != "a,b\n1,2" {
		t.Errorf("text: %q %q", rec.Header().Get("Content-Type"), rec.Body)
	}
}

func TestCookies(t *testing.T) {
	h := handler(t, fullApp(t, Config{}))
	rec := do(h, "GET", "/cookies", "")
	wantStatus(t, rec, 204)
	var names []string
	for _, c := range rec.Result().Cookies() {
		names = append(names, c.Name+"="+c.Value)
	}
	if want := []string{"one=1", "ptr=2", "l1=3", "p1=4"}; !slices.Equal(names, want) {
		t.Errorf("cookies = %v, want %v", names, want)
	}
}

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

func TestMiddlewareOrder(t *testing.T) {
	var mu sync.Mutex
	var order []string
	note := func(name string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				order = append(order, name+" in")
				mu.Unlock()
				w.Header().Add("X-Order", name)
				next.ServeHTTP(w, r)
				mu.Lock()
				order = append(order, name+" out")
				mu.Unlock()
			})
		}
	}
	h := handler(t, fullApp(t, Config{Middleware: []func(http.Handler) http.Handler{note("a"), note("b")}}))
	rec := do(h, "GET", "/ping", "")
	wantStatus(t, rec, 200)
	if want := []string{"a in", "b in", "b out", "a out"}; !slices.Equal(order, want) {
		t.Errorf("order = %v, want %v", order, want)
	}
	if got := rec.Header().Values("X-Order"); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("X-Order = %v", got)
	}
}

func TestTrailingSlashIsExact(t *testing.T) {
	app := fullApp(t, Config{})
	h := handler(t, app)
	wantStatus(t, do(h, "GET", "/files/", ""), 200)
	wantStatus(t, do(h, "GET", "/files/x", ""), 404)
	spec, err := Spec(app)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(spec), "{$}") || !strings.Contains(string(spec), `"/files/"`) {
		t.Errorf("spec paths are not clean: %s", spec)
	}
}

func TestRouteConflict(t *testing.T) {
	app := core.New(API{}, New(Config{}))
	app.HTTP("GET /a/{x}").Command(func(context.Context, pathX) (string, core.NoErrors) { return "", nil })
	app.HTTP("GET /a/{y}").Command(func(context.Context, pathY) (string, core.NoErrors) { return "", nil })
	err := app.Build()
	if err == nil || !strings.Contains(err.Error(), "web_test.go:") || !strings.Contains(err.Error(), "GET /a/{y}") {
		t.Fatalf("Build() = %v, want a conflict at the command's line", err)
	}
}

func specOf(t *testing.T, app *API) map[string]any {
	t.Helper()
	b, err := Spec(app)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func at(t *testing.T, m any, path ...string) any {
	t.Helper()
	for _, p := range path {
		next, ok := m.(map[string]any)[p]
		if !ok {
			t.Fatalf("no %q in path %v", p, path)
		}
		m = next
	}
	return m
}

func TestOpenAPI(t *testing.T) {
	app, _ := build(t, Config{Title: "T", Version: "1.2", Description: "D"}, func(app *API) {
		app.OnOpenAPI(func(doc *openapi.Document) {
			doc.Components.SecuritySchemes = map[string]openapi.SecurityScheme{"bearer": {Type: "http", Scheme: "bearer"}}
			for _, ops := range doc.Paths {
				for _, op := range ops {
					op.Security = []map[string][]string{{"bearer": {}}}
				}
			}
			doc.Paths["/ping"]["get"].Security = []map[string][]string{} // public
		})
		app.HTTP("POST /items/{id}").Command(createItem)
		app.HTTP("GET /raw/bytes").Command(func(context.Context, core.NoInput) (rawOut, core.NoErrors) { return rawOut{}, nil })
		app.HTTP("GET /fail").Command(fail)
		app.HTTP("GET /gone").Command(gone)
		app.HTTP("GET /ping").Command(ok)
		app.HTTP("GET /cookies").Command(func(context.Context, core.NoInput) (cookieOut, core.NoErrors) { return cookieOut{}, nil })
	})
	spec := specOf(t, app)
	if spec["openapi"] != "3.1.0" || at(t, spec, "info", "title") != "T" || at(t, spec, "info", "version") != "1.2" || at(t, spec, "info", "description") != "D" {
		t.Errorf("header = %v", spec)
	}
	post := at(t, spec, "paths", "/items/{id}", "post").(map[string]any)
	params := map[string]string{}
	for _, p := range post["parameters"].([]any) {
		p := p.(map[string]any)
		params[p["name"].(string)] = p["in"].(string)
	}
	if want := map[string]string{"id": "path", "limit": "query", "wait": "query", "X-Trace": "header", "sid": "cookie"}; len(params) != len(want) {
		t.Errorf("params = %v", params)
	} else {
		for k, v := range want {
			if params[k] != v {
				t.Errorf("param %s in %q, want %q", k, params[k], v)
			}
		}
	}
	if at(t, post, "requestBody", "required") != true {
		t.Errorf("request body is not required")
	}
	responses := post["responses"].(map[string]any)
	for _, status := range []string{"200", "201", "400", "413", "415", "500"} {
		if responses[status] == nil {
			t.Errorf("no %s response in %v", status, responses)
		}
	}
	at(t, post, "responses", "201", "headers", "Location")
	at(t, spec, "paths", "/items/{id}", "post", "responses", "201", "content", "application/json")

	at(t, spec, "paths", "/raw/bytes", "get", "responses", "200", "content", "image/png")
	cookieHeaders := at(t, spec, "paths", "/cookies", "get", "responses", "204", "headers", "Set-Cookie", "schema", "type")
	if cookieHeaders != "array" {
		t.Errorf("Set-Cookie schema = %v", cookieHeaders)
	}

	oneOf := at(t, spec, "paths", "/gone", "get", "responses", "404", "content", "application/problem+json", "schema", "oneOf")
	if len(oneOf.([]any)) != 2 {
		t.Errorf("oneOf = %v", oneOf)
	}
	at(t, spec, "paths", "/fail", "get", "responses", "429", "headers", "Retry-After")
	at(t, spec, "paths", "/fail", "get", "responses", "402")

	if sec := at(t, spec, "paths", "/items/{id}", "post", "security").([]any); len(sec) != 1 {
		t.Errorf("security = %v", sec)
	}
	if sec := at(t, spec, "paths", "/ping", "get", "security").([]any); len(sec) != 0 {
		t.Errorf("public security = %v", sec)
	}
	at(t, spec, "components", "securitySchemes", "bearer")

	rec := do(handler(t, app), "GET", "/openapi.json", "")
	wantStatus(t, rec, 200)
	if rec.Header().Get("Content-Type") != "application/json" {
		t.Errorf("Content-Type = %q", rec.Header().Get("Content-Type"))
	}
	want, _ := Spec(app)
	if rec.Body.String() != string(want) {
		t.Errorf("route and Spec differ")
	}
}

func TestOpenAPIPaths(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cfg    Config
		route  string
		served bool
	}{
		{"custom", Config{OpenAPIPath: "/docs/api.json"}, "/docs/api.json", true},
		{"default gone", Config{OpenAPIPath: "/docs/api.json"}, "/openapi.json", false},
		{"dash", Config{OpenAPIPath: "-"}, "/openapi.json", false},
		{"disabled", Config{DisableOpenAPI: true}, "/openapi.json", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, _ := build(t, tc.cfg, func(app *API) { app.HTTP("GET /ping").Command(ok) })
			rec := do(handler(t, app), "GET", tc.route, "")
			if got := rec.Code == 200; got != tc.served {
				t.Errorf("GET %s: status %d, served = %v, want %v", tc.route, rec.Code, got, tc.served)
			}
			if _, err := Spec(app); err != nil {
				t.Error(err)
			}
		})
	}
	srv := New(Config{OpenAPIPath: "/ping"})
	app := core.New(API{}, srv)
	app.HTTP("GET /ping").Command(ok)
	if err := app.Build(); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Errorf("Build() = %v, want a clash with /ping", err)
	}
}

type mockMount struct {
	path string
	h    http.Handler
}

func (*mockMount) Name() string                                   { return "mcp" }
func (*mockMount) Attach(channel.Key, *core.Built) error          { return nil }
func (m *mockMount) MountHTTP(channel.Key) (string, http.Handler) { return m.path, m.h }

func TestMount(t *testing.T) {
	var methods []string
	m := &mockMount{"/mcp", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		_, _ = io.WriteString(w, "mounted")
	})}
	app, _ := build(t, Config{}, func(app *API) { app.HTTP("GET /ping").Command(ok) }, m)
	h := handler(t, app)
	for _, method := range []string{"POST", "GET", "DELETE"} {
		if rec := do(h, method, "/mcp", ""); rec.Code != 200 || rec.Body.String() != "mounted" {
			t.Errorf("%s /mcp: %d %q", method, rec.Code, rec.Body)
		}
	}
	if !slices.Equal(methods, []string{"POST", "GET", "DELETE"}) {
		t.Errorf("methods = %v", methods)
	}
	wantStatus(t, do(h, "GET", "/ping", ""), 200)
}

func TestMountRejections(t *testing.T) {
	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	for _, tc := range []struct {
		name  string
		mount *mockMount
		want  string
	}{
		{"command clash", &mockMount{"/ping", h}, "already used"},
		{"no slash", &mockMount{"mcp", h}, "must start with /"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := core.New(API{}, New(Config{}), tc.mount)
			app.HTTP("GET /ping").Command(ok)
			if err := app.Build(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Build() = %v, want %q", err, tc.want)
			}
		})
	}
	srv := New(Config{})
	app := core.New(API{}, srv)
	app.HTTP("GET /ping").Command(ok)
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	err := srv.Mount(channel.Key{}, []channel.HTTPMounter{&mockMount{"/x", h}, &mockMount{"", h}, &mockMount{"/y", nil}, &mockMount{"/x", h}})
	if err == nil || !strings.Contains(err.Error(), `"/x" is already used`) {
		t.Errorf("Mount() = %v, want a duplicate", err)
	}
}

type served struct {
	srv    *Server
	cancel context.CancelFunc
	done   chan error
	addr   string
}

func serve(t *testing.T, cfg Config, setup func(*API)) *served {
	t.Helper()
	ready := make(chan string, 1)
	cfg.Addr = "127.0.0.1:0"
	cfg.OnReady = func(addr string) { ready <- addr }
	_, srv := build(t, cfg, setup)
	ctx, cancel := context.WithCancel(context.Background())
	s := &served{srv: srv, cancel: cancel, done: make(chan error, 1)}
	go func() { s.done <- srv.Serve(channel.Key{}, ctx) }()
	select {
	case s.addr = <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("OnReady was not called")
	}
	t.Cleanup(cancel)
	return s
}

func (s *served) get(path string) (chan int, chan error) {
	status, failed := make(chan int, 1), make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + s.addr + path)
		if err != nil {
			failed <- err
			return
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, resp.Body)
		status <- resp.StatusCode
	}()
	return status, failed
}

func (s *served) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-s.done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return")
		return nil
	}
}

func TestServeDrains(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	s := serve(t, Config{}, func(app *API) {
		app.HTTP("GET /slow").Command(func(context.Context, core.NoInput) (string, core.NoErrors) {
			close(started)
			<-release
			return "done", nil
		})
	})
	status, failed := s.get("/slow")
	<-started
	s.cancel()
	// Shutdown closes the listener first: once a dial fails, /slow is still running and must drain.
	for {
		conn, err := net.Dial("tcp", s.addr)
		if err != nil {
			break
		}
		_ = conn.Close()
	}
	close(release)
	if err := s.wait(t); err != nil {
		t.Fatalf("Serve() = %v, want nil", err)
	}
	select {
	case code := <-status:
		if code != 200 {
			t.Errorf("status = %d", code)
		}
	case err := <-failed:
		t.Errorf("the running request failed: %v", err)
	}
	if _, err := http.Get("http://" + s.addr + "/slow"); err == nil {
		t.Errorf("the server still takes requests")
	}
}

func TestServeCancelsLingeringRequests(t *testing.T) {
	started := make(chan struct{})
	s := serve(t, Config{ShutdownTimeout: 100 * time.Millisecond}, func(app *API) {
		app.HTTP("GET /wait").Command(func(ctx context.Context, _ core.NoInput) (string, core.NoErrors) {
			close(started)
			<-ctx.Done()
			return "", nil
		})
	})
	_, _ = s.get("/wait")
	<-started
	s.cancel()
	if err := s.wait(t); err != nil {
		t.Fatalf("Serve() = %v, want nil: the handler sees its context end", err)
	}
}

func TestServeShutdownTimeout(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	s := serve(t, Config{ShutdownTimeout: 100 * time.Millisecond}, func(app *API) {
		app.HTTP("GET /stuck").Command(func(context.Context, core.NoInput) (string, core.NoErrors) {
			close(started)
			<-release
			return "", nil
		})
	})
	defer close(release)
	_, _ = s.get("/stuck")
	<-started
	s.cancel()
	err := s.wait(t)
	if !errors.Is(err, ErrShutdownTimeout) || !strings.Contains(err.Error(), "1 remaining") {
		t.Fatalf("Serve() = %v, want ErrShutdownTimeout with 1 remaining", err)
	}
}

func TestServeListenError(t *testing.T) {
	s := serve(t, Config{}, func(app *API) { app.HTTP("GET /ping").Command(ok) })
	defer s.cancel()
	_, srv := build(t, Config{Addr: s.addr}, func(app *API) { app.HTTP("GET /ping").Command(ok) })
	if err := srv.Serve(channel.Key{}, context.Background()); err == nil {
		t.Fatal("Serve() on a taken address succeeded")
	}
}

func TestExecServes(t *testing.T) {
	ready := make(chan string, 1)
	srv := New(Config{Addr: "127.0.0.1:0", OnReady: func(addr string) { ready <- addr }})
	app := core.New(API{}, srv)
	app.HTTP("GET /ping").Command(ok)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Exec(ctx) }()
	addr := <-ready
	resp, err := http.Get("http://" + addr + "/ping")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("status = %d", resp.StatusCode)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Exec() = %v", err)
	}
}

func TestBufferPool(t *testing.T) {
	b := getBuffer()
	b.Grow(maxPooledBuffer * 2)
	putBuffer(b)
	if again := getBuffer(); again.Cap() > maxPooledBuffer {
		t.Errorf("a big buffer came back from the pool")
	}
}

func TestUnicodePathParameters(t *testing.T) {
	type bookIn struct {
		Título string `json:"título"`
	}
	type fileIn struct {
		Ruta string `json:"ruta"`
	}
	app, _ := build(t, Config{}, func(app *API) {
		app.HTTP("GET /libros/{título}").Command(func(_ context.Context, in bookIn) (bookIn, core.NoErrors) {
			return in, nil
		})
		app.HTTP("GET /archivos/{ruta...}").Command(func(_ context.Context, in fileIn) (fileIn, core.NoErrors) {
			return in, nil
		})
	})
	h := handler(t, app)
	rec := do(h, http.MethodGet, "/libros/quijote", "")
	wantStatus(t, rec, http.StatusOK)
	if got := decode(t, rec)["título"]; got != "quijote" {
		t.Fatalf("título = %v, want quijote", got)
	}
	rec = do(h, http.MethodGet, "/archivos/a/b/c.txt", "")
	wantStatus(t, rec, http.StatusOK)
	if got := decode(t, rec)["ruta"]; got != "a/b/c.txt" {
		t.Fatalf("ruta = %v, want a/b/c.txt", got)
	}
	specBytes, err := Spec(app)
	if err != nil {
		t.Fatal(err)
	}
	var doc openapi.Document
	if err := json.Unmarshal(specBytes, &doc); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		name string
	}{
		{"/libros/{título}", "título"},
		{"/archivos/{ruta}", "ruta"},
	} {
		op := doc.Paths[tc.path]["get"]
		if op == nil || len(op.Parameters) != 1 || op.Parameters[0].Name != tc.name || op.Parameters[0].In != "path" {
			t.Fatalf("openapi path %s = %#v", tc.path, op)
		}
	}
}

func TestConfigTimeouts(t *testing.T) {
	def := New(Config{})
	if def.cfg.ReadTimeout != 30*time.Second || def.cfg.IdleTimeout != 60*time.Second {
		t.Fatalf("defaults = ReadTimeout:%v IdleTimeout:%v", def.cfg.ReadTimeout, def.cfg.IdleTimeout)
	}
	custom := New(Config{ReadTimeout: 12 * time.Second, IdleTimeout: 25 * time.Second})
	if custom.cfg.ReadTimeout != 12*time.Second || custom.cfg.IdleTimeout != 25*time.Second {
		t.Fatalf("custom = ReadTimeout:%v IdleTimeout:%v", custom.cfg.ReadTimeout, custom.cfg.IdleTimeout)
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
	e.writeError(rec, core.ValidationErrors(core.FieldError{Field: "x", Message: "bad"}))
	wantStatus(t, rec, http.StatusBadRequest)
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

func TestDefaultOpenAPIInfo(t *testing.T) {
	app, _ := build(t, Config{}, func(app *API) { app.HTTP("GET /ping").Command(ok) })
	spec := specOf(t, app)
	if at(t, spec, "info", "title") != "API" || at(t, spec, "info", "version") != "0.0.0" {
		t.Errorf("info = %v", spec["info"])
	}
}

func TestStaticRoutingAndMuxSemantics(t *testing.T) {
	m := &mockMount{"/sub/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, "mounted:"+r.Method+":"+r.URL.Path)
	})}

	var streamFlusher, streamHijacker, streamDeadlineOK bool
	app, srv := build(t, Config{}, func(app *API) {
		app.HTTP("HEAD /head-first").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
		app.HTTP("GET /head-first").Command(ok)

		app.HTTP("GET /get-first").Command(ok)
		app.HTTP("HEAD /get-first").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})

		app.HTTP("GET /ping").Command(ok)
		app.HTTP("GET /exact/").Command(ok)
		app.HTTP("GET /sub/item").Command(ok)
		app.HTTP("GET /stream/{id}").Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, streamFlusher = w.(http.Flusher)
			_, streamHijacker = w.(http.Hijacker)
			rc := http.NewResponseController(w)
			streamDeadlineOK = rc.SetWriteDeadline(time.Now().Add(time.Second)) == nil
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "stream:"+r.PathValue("id"))
		}))
	}, m)

	if srv.staticRoutes[methodIndex(http.MethodHead)]["/head-first"] == srv.staticRoutes[methodIndex(http.MethodGet)]["/head-first"] {
		t.Fatal("GET /head-first overwrote explicit HEAD /head-first in staticRoutes")
	}
	if srv.staticRoutes[methodIndex(http.MethodHead)]["/get-first"] == srv.staticRoutes[methodIndex(http.MethodGet)]["/get-first"] {
		t.Fatal("explicit HEAD /get-first did not override implicit GET->HEAD in staticRoutes")
	}
	if srv.staticRoutes[methodIndex(http.MethodHead)]["/ping"] != srv.staticRoutes[methodIndex(http.MethodGet)]["/ping"] {
		t.Fatal("GET /ping did not populate HEAD /ping in staticRoutes")
	}
	if _, ok := srv.staticRoutes[methodIndex(http.MethodGet)]["/sub/item"]; ok {
		t.Fatal("Mount(/sub/) did not drop overlapping static route /sub/item")
	}

	h := handler(t, app)
	// Explicit HEAD returns 204 (from HEAD handler), implicit HEAD returns 200 (from GET handler).
	wantStatus(t, do(h, http.MethodHead, "/head-first", ""), http.StatusNoContent)
	wantStatus(t, do(h, http.MethodHead, "/get-first", ""), http.StatusNoContent)
	wantStatus(t, do(h, http.MethodHead, "/ping", ""), http.StatusOK)

	// Mounted subtree + overlapping command route preserve ServeMux precedence.
	wantStatus(t, do(h, http.MethodGet, "/sub/item", ""), http.StatusOK)
	postSub := do(h, http.MethodPost, "/sub/item", "")
	wantStatus(t, postSub, http.StatusAccepted)
	if postSub.Body.String() != "mounted:POST:/sub/item" {
		t.Fatalf("POST /sub/item = %q", postSub.Body.String())
	}

	// Trailing slash static route keeps exact-only + redirect semantics.
	wantStatus(t, do(h, http.MethodGet, "/exact/", ""), http.StatusOK)
	wantStatus(t, do(h, http.MethodGet, "/exact/more", ""), http.StatusNotFound)
	redir := do(h, http.MethodGet, "/exact", "")
	if redir.Code != http.StatusTemporaryRedirect || redir.Header().Get("Location") != "/exact/" {
		t.Fatalf("GET /exact = %d Location=%q", redir.Code, redir.Header().Get("Location"))
	}

	// Unclean paths always fall back to s.mux for canonical redirects.
	for _, tc := range []struct {
		rawPath string
		wantLoc string
	}{
		{"/a/../ping", "/ping"},
		{"/./ping", "/ping"},
		{"//ping", "/ping"},
		{"/ping/.", "/ping"},
		{"/ping/..", "/"},
	} {
		rec := do(h, http.MethodGet, tc.rawPath, "")
		if rec.Code/100 != 3 || rec.Header().Get("Location") != tc.wantLoc {
			t.Fatalf("GET %s = %d Location=%q, want redirect to %s", tc.rawPath, rec.Code, rec.Header().Get("Location"), tc.wantLoc)
		}
	}

	// Percent-encoded static path goes through ServeMux too.
	encReq := httptest.NewRequest(http.MethodGet, "/%70ing", nil)
	encRec := httptest.NewRecorder()
	h.ServeHTTP(encRec, encReq)
	wantStatus(t, encRec, http.StatusOK)

	// Escaped slash %2F must not match /sub/item.
	escSlashReq := httptest.NewRequest(http.MethodGet, "/sub%2Fitem", nil)
	escSlashRec := httptest.NewRecorder()
	h.ServeHTTP(escSlashRec, escSlashReq)
	wantStatus(t, escSlashRec, http.StatusNotFound)

	// OPTIONS * keeps net/http ServeMux handling.
	optReq := httptest.NewRequest(http.MethodOptions, "/", nil)
	optReq.RequestURI = "*"
	optRec := httptest.NewRecorder()
	h.ServeHTTP(optRec, optReq)
	wantStatus(t, optRec, http.StatusBadRequest)
	if optRec.Header().Get("Connection") != "close" {
		t.Fatalf("OPTIONS * Connection = %q, want close", optRec.Header().Get("Connection"))
	}

	// 404/405 keep nosniff and problem+json, and HEAD 405 has no body.
	notAllowed := do(h, http.MethodDelete, "/ping", "")
	wantStatus(t, notAllowed, http.StatusMethodNotAllowed)
	if notAllowed.Header().Get("X-Content-Type-Options") != "nosniff" || notAllowed.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("405 headers = %v", notAllowed.Header())
	}
	head405 := do(h, http.MethodHead, "/exact/more", "")
	wantStatus(t, head405, http.StatusNotFound)
	if head405.Body.Len() != 0 || head405.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("HEAD 404 = len:%d headers:%v", head405.Body.Len(), head405.Header())
	}

	// probeWriter unwraps to the untouched real ResponseWriter on parameterized routes.
	ts := httptest.NewServer(h)
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/stream/42")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "stream:42" {
		t.Fatalf("GET /stream/42 = %d %q", resp.StatusCode, body)
	}
	if !streamFlusher || !streamHijacker || !streamDeadlineOK {
		t.Fatalf("stream capabilities: flusher=%v hijacker=%v deadline=%v", streamFlusher, streamHijacker, streamDeadlineOK)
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

func TestHeaderSinkAndErrorTypeSwitch(t *testing.T) {
	sink := &headerSink{}
	if got := sink.snapshot(); got != nil {
		t.Fatalf("empty snapshot = %v, want nil", got)
	}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			sink.WriteResponseHeader("X-Item", fmt.Sprint(i), true)
			_ = sink.snapshot()
		})
	}
	wg.Wait()
	if snap := sink.snapshot(); len(snap) != 8 {
		t.Fatalf("snapshot len = %d, want 8", len(snap))
	}
	sink.close()
	sink.WriteResponseHeader("X-After-Close", "ignored", false)
	if snap := sink.snapshot(); len(snap) != 0 {
		t.Fatalf("snapshot after close = %v, want empty", snap)
	}

	app, _ := build(t, Config{}, func(app *API) {
		app.HTTP("GET /check").Command(gone)
	})
	e, err := newEndpoint(app.Commands()[0], 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"direct httpError", &httpError{http.StatusTeapot, "teapot", "short"}, http.StatusTeapot},
		{"wrapped httpError", fmt.Errorf("wrap: %w", &httpError{http.StatusUnsupportedMediaType, "bad", "bad"}), http.StatusUnsupportedMediaType},
		{"typed nil httpError", (*httpError)(nil), http.StatusInternalServerError},
		{"direct core.Error", &core.Error{Category: core.CategoryConflict, Code: "conflict", Message: "dup"}, http.StatusConflict},
		{"wrapped core.Error", fmt.Errorf("wrap: %w", &core.Error{Category: core.CategoryForbidden, Code: "no", Message: "no"}), http.StatusForbidden},
		{"typed nil core.Error", (*core.Error)(nil), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			e.writeError(rec, tc.err)
			wantStatus(t, rec, tc.want)
		})
	}
}

func TestShardedInFlightCount(t *testing.T) {
	srv := New(Config{})
	const workers = 32
	entered := make(chan struct{}, workers)
	release := make(chan struct{})
	h := srv.track(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		entered <- struct{}{}
		<-release
	}))
	var wg sync.WaitGroup
	for i := range workers {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/%d", i), nil)
		wg.Go(func() {
			h.ServeHTTP(httptest.NewRecorder(), req)
		})
	}
	for range workers {
		<-entered
	}
	if got := srv.inFlightCount(); got != workers {
		close(release)
		wg.Wait()
		t.Fatalf("inFlightCount = %d, want %d", got, workers)
	}
	close(release)
	wg.Wait()
	if got := srv.inFlightCount(); got != 0 {
		t.Fatalf("inFlightCount after completion = %d, want 0", got)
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

func TestReplyBoolAndLargeContentLength(t *testing.T) {
	large := strings.Repeat("a", 5000)
	app, _ := build(t, Config{}, func(app *API) {
		app.HTTP("GET /true").Command(func(context.Context, core.NoInput) (bool, core.NoErrors) { return true, nil })
		app.HTTP("GET /false").Command(func(context.Context, core.NoInput) (bool, core.NoErrors) { return false, nil })
		app.HTTP("GET /ptr-true").Command(func(context.Context, core.NoInput) (*bool, core.NoErrors) {
			v := true
			return &v, nil
		})
		app.HTTP("GET /ptr-nil").Command(func(context.Context, core.NoInput) (*bool, core.NoErrors) { return nil, nil })
		app.HTTP("GET /large").Command(func(context.Context, core.NoInput) (string, core.NoErrors) { return large, nil })
	})
	h := handler(t, app)
	for _, tc := range []struct {
		path, want string
	}{
		{"/true", "true"},
		{"/false", "false"},
		{"/ptr-true", "true"},
		{"/ptr-nil", "null"},
	} {
		rec := do(h, http.MethodGet, tc.path, "")
		wantStatus(t, rec, http.StatusOK)
		if rec.Body.String() != tc.want || rec.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("%s = %q (%q), want %q", tc.path, rec.Body.String(), rec.Header().Get("Content-Type"), tc.want)
		}
	}
	rec := do(h, http.MethodGet, "/large", "")
	wantStatus(t, rec, http.StatusOK)
	if got, want := rec.Header().Get("Content-Length"), strconv.Itoa(len(large)+2); got != want {
		t.Fatalf("Content-Length = %q, want %q", got, want)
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

func TestStripRegisteredAt(t *testing.T) {
	re := regexp.MustCompile(` \(registered at [^)]*\)`)
	cases := []string{
		"",
		"pattern conflicts with another",
		"pattern A (registered at foo.go:10) conflicts",
		"pattern A (registered at foo.go:10) conflicts with B (registered at bar.go:20)",
		" (registered at a) (registered at b)",
		"empty parens (registered at ) done",
		"unclosed (registered at foo.go:10",
		"first (registered at a.go:1) then unclosed (registered at b.go:2",
		"nested (registered at x (registered at y) z",
		"multiline (registered at line1\nline2) end",
		"no leading space(registered at foo.go:1)",
	}
	for _, s := range cases {
		want := re.ReplaceAllString(s, "")
		if got := stripRegisteredAt(s); got != want {
			t.Errorf("stripRegisteredAt(%q) = %q, want %q", s, got, want)
		}
	}
}

func TestPostBuildHeapTrim(t *testing.T) {
	type nineParams struct {
		P1 string `json:"p1" http:"query=p1"`
		P2 string `json:"p2" http:"query=p2"`
		P3 string `json:"p3" http:"query=p3"`
		P4 string `json:"p4" http:"query=p4"`
		P5 string `json:"p5" http:"query=p5"`
		P6 string `json:"p6" http:"query=p6"`
		P7 string `json:"p7" http:"query=p7"`
		P8 string `json:"p8" http:"query=p8"`
		P9 string `json:"p9" http:"query=p9"`
	}

	app, srv := build(t, Config{}, func(app *API) {
		app.HTTP("GET /zero").Command(ok)
		app.HTTP("GET /one-err").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[NoCredit]) {
			return core.NoOutput{}, NoCredit{}
		})
		app.HTTP("GET /two-err").Command(gone)
		app.HTTP("GET /nine").Command(func(_ context.Context, in nineParams) (string, core.NoErrors) {
			return in.P1 + in.P9, nil
		})
	})

	// Build-time paths map must be cleared after Mount.
	if srv.paths != nil {
		t.Fatalf("srv.paths was not cleared after Build: %v", srv.paths)
	}
	// Check endpoint map allocations for each command.
	cmds := app.Commands()
	eZero, err := newEndpoint(cmds[0], 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if eZero.source != nil || eZero.errStatus != nil || eZero.singleErrStatus != 0 {
		t.Fatalf("zero-param/zero-err endpoint allocated maps: source=%v errStatus=%v single=%d", eZero.source, eZero.errStatus, eZero.singleErrStatus)
	}

	eOne, err := newEndpoint(cmds[1], 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if eOne.source != nil || eOne.errStatus != nil || eOne.singleErrCode != "no_credit" || eOne.singleErrStatus != 402 {
		t.Fatalf("single-err endpoint = source:%v errStatus:%v single:(%q,%d)", eOne.source, eOne.errStatus, eOne.singleErrCode, eOne.singleErrStatus)
	}

	eTwo, err := newEndpoint(cmds[2], 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if eTwo.source != nil || len(eTwo.errStatus) != 2 {
		t.Fatalf("two-err endpoint = source:%v errStatus:%v", eTwo.source, eTwo.errStatus)
	}

	eNine, err := newEndpoint(cmds[3], 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(eNine.source) != 9 {
		t.Fatalf("nine-param endpoint source len = %d, want 9", len(eNine.source))
	}

	// Verify runtime behavior for single-error and >8-param endpoints.
	h := handler(t, app)
	wantStatus(t, do(h, http.MethodGet, "/one-err", ""), http.StatusPaymentRequired)
	rec := do(h, http.MethodGet, "/nine?p1=a&p9=z", "")
	wantStatus(t, rec, http.StatusOK)
	if strings.TrimSpace(rec.Body.String()) != `"az"` {
		t.Fatalf("/nine body = %q, want %q", rec.Body.String(), `"az"`)
	}
}

func TestLazyOpenAPIWhenDisabled(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"DisableOpenAPI", Config{Title: "Lazy API", DisableOpenAPI: true}},
		{"OpenAPIPathDash", Config{Title: "Lazy API", OpenAPIPath: "-"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, srv := build(t, tc.cfg, func(app *API) {
				app.HTTP("GET /ping").Command(ok)
			})
			if srv.spec != nil {
				t.Fatal("expected OpenAPI spec to be deferred when disabled without Docs")
			}
			if srv.specBuilt == nil {
				t.Fatal("expected deferred specBuilt to be retained until first Spec call")
			}

			// Concurrent Spec(app) calls must be race-free and return identical valid JSON.
			const callers = 16
			results := make([][]byte, callers)
			errs := make([]error, callers)
			var wg sync.WaitGroup
			for i := range callers {
				wg.Go(func() {
					results[i], errs[i] = Spec(app)
				})
			}
			wg.Wait()
			for i := range callers {
				if errs[i] != nil {
					t.Fatalf("caller %d Spec() error = %v", i, errs[i])
				}
				if i > 0 && !bytes.Equal(results[i], results[0]) {
					t.Fatalf("caller %d got differing spec bytes", i)
				}
			}
			var doc openapi.Document
			if err := json.Unmarshal(results[0], &doc); err != nil {
				t.Fatalf("unmarshal lazy spec: %v", err)
			}
			if doc.Info.Title != "Lazy API" || doc.Paths["/ping"]["get"] == nil {
				t.Fatalf("unexpected lazy spec doc: %+v", doc)
			}
			if srv.specBuilt != nil || srv.specEndpoints != nil {
				t.Fatal("expected specBuilt and specEndpoints to be nil after first Spec call")
			}
		})
	}

	// Duplicate OpenAPI paths ({x} vs {x...}) must still fail at Build time even when disabled.
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"DisableOpenAPI duplicate", Config{DisableOpenAPI: true}},
		{"OpenAPIPathDash duplicate", Config{OpenAPIPath: "-"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := core.New(API{}, New(tc.cfg))
			app.HTTP("GET /files/{x}").Command(func(_ context.Context, in pathX) (string, core.NoErrors) { return in.X, nil })
			app.HTTP("GET /files/{x...}").Command(func(_ context.Context, in pathX) (string, core.NoErrors) { return in.X, nil })
			err := app.Build()
			if err == nil || !strings.Contains(err.Error(), "GET /files/{x} is also documented at") {
				t.Fatalf("Build() = %v, want duplicate OpenAPI path error", err)
			}
		})
	}

	// When Docs is configured (or OpenAPI is enabled), spec is still built eagerly during Build.
	t.Run("eager_with_docs", func(t *testing.T) {
		_, srv := build(t, Config{
			DisableOpenAPI: true,
			Docs:           &DocsConfig{Renderer: SwaggerUI()},
		}, func(app *API) {
			app.HTTP("GET /ping").Command(ok)
		})
		if srv.spec == nil || srv.specBuilt != nil {
			t.Fatal("expected eager spec build when Docs is configured")
		}
	})
}

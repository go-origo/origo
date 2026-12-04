package web

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/internal/channel"
	"github.com/gowuwu/gowuwu/openapi"
)

type API struct{ gowuwu.Core[API] }

// ---- commands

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

func createItem(_ context.Context, in itemIn) (itemOut, gowuwu.NoErrors) {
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

type NotThere struct{ gowuwu.NotFound[NotThere] }

type TooMany struct {
	gowuwu.Limited[TooMany]
	RetryAfter int           `http:"header=Retry-After"`
	Max        int           `json:"max"`
	Cooldown   time.Duration `json:"cooldown"`
}

type NoCredit struct {
	gowuwu.Forbidden[NoCredit] `http:"status=402" message:"no credit left"`
}

type Gone struct {
	gowuwu.NotFound[Gone]
	ID string `json:"id"`
}

type modeIn struct {
	Mode string `json:"mode"`
}

func fail(_ context.Context, in modeIn) (gowuwu.NoOutput, gowuwu.Err3[NotThere, TooMany, NoCredit]) {
	switch in.Mode {
	case "missing":
		return gowuwu.NoOutput{}, NotThere{}
	case "limit":
		return gowuwu.NoOutput{}, TooMany{RetryAfter: 7, Max: 10, Cooldown: 5 * time.Second}
	case "credit":
		return gowuwu.NoOutput{}, NoCredit{}
	case "other":
		return gowuwu.NoOutput{}, errors.New("secret detail")
	}
	return gowuwu.NoOutput{}, nil
}

func gone(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.Err2[NotThere, Gone]) {
	return gowuwu.NoOutput{}, Gone{ID: "7"}
}

type pathX struct {
	X string `json:"x"`
}
type pathY struct {
	Y string `json:"y"`
}

func ok(context.Context, gowuwu.NoInput) (string, gowuwu.NoErrors) { return "ok", nil }

// ---- helpers

func build(t *testing.T, cfg Config, setup func(*API), extra ...gowuwu.Channel) (*API, *Server) {
	t.Helper()
	srv := New(cfg)
	app := gowuwu.New(API{}, append([]gowuwu.Channel{srv}, extra...)...)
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
		app.HTTP("GET /raw/bytes").Command(func(context.Context, gowuwu.NoInput) (rawOut, gowuwu.NoErrors) {
			return rawOut{Data: []byte{0x89, 'P', 'N', 'G'}}, nil
		})
		app.HTTP("GET /raw/text").Command(func(context.Context, gowuwu.NoInput) (textOut, gowuwu.NoErrors) {
			return textOut{Type: "text/csv", Text: "a,b\n1,2"}, nil
		})
		app.HTTP("GET /cookies").Command(func(context.Context, gowuwu.NoInput) (cookieOut, gowuwu.NoErrors) {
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
		app.HTTP("POST /ping").Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.NoErrors) {
			return gowuwu.NoOutput{}, nil
		})
	})
	return app
}

// ---- binding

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

// ---- responses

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

// ---- middleware, routes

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
	app := gowuwu.New(API{}, New(Config{}))
	app.HTTP("GET /a/{x}").Command(func(context.Context, pathX) (string, gowuwu.NoErrors) { return "", nil })
	app.HTTP("GET /a/{y}").Command(func(context.Context, pathY) (string, gowuwu.NoErrors) { return "", nil })
	err := app.Build()
	if err == nil || !strings.Contains(err.Error(), "web_test.go:") || !strings.Contains(err.Error(), "GET /a/{y}") {
		t.Fatalf("Build() = %v, want a conflict at the command's line", err)
	}
}

// ---- OpenAPI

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
		app.HTTP("GET /raw/bytes").Command(func(context.Context, gowuwu.NoInput) (rawOut, gowuwu.NoErrors) { return rawOut{}, nil })
		app.HTTP("GET /fail").Command(fail)
		app.HTTP("GET /gone").Command(gone)
		app.HTTP("GET /ping").Command(ok)
		app.HTTP("GET /cookies").Command(func(context.Context, gowuwu.NoInput) (cookieOut, gowuwu.NoErrors) { return cookieOut{}, nil })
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

	// Same status, errors with and without data: oneOf.
	oneOf := at(t, spec, "paths", "/gone", "get", "responses", "404", "content", "application/problem+json", "schema", "oneOf")
	if len(oneOf.([]any)) != 2 {
		t.Errorf("oneOf = %v", oneOf)
	}
	at(t, spec, "paths", "/fail", "get", "responses", "429", "headers", "Retry-After")
	at(t, spec, "paths", "/fail", "get", "responses", "402")

	// OnOpenAPI ran: private by default, public override kept as an empty list.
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
			if _, err := Spec(app); err != nil { // Spec works whatever the route does
				t.Error(err)
			}
		})
	}
	srv := New(Config{OpenAPIPath: "/ping"})
	app := gowuwu.New(API{}, srv)
	app.HTTP("GET /ping").Command(ok)
	if err := app.Build(); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Errorf("Build() = %v, want a clash with /ping", err)
	}
}

// ---- Mount

type mockMount struct {
	path string
	h    http.Handler
}

func (*mockMount) Name() string                                   { return "mcp" }
func (*mockMount) Attach(channel.Key, *gowuwu.Built) error        { return nil }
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
			app := gowuwu.New(API{}, New(Config{}), tc.mount)
			app.HTTP("GET /ping").Command(ok)
			if err := app.Build(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Build() = %v, want %q", err, tc.want)
			}
		})
	}
	// Duplicate mounts and empty ones.
	srv := New(Config{})
	app := gowuwu.New(API{}, srv)
	app.HTTP("GET /ping").Command(ok)
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	err := srv.Mount(channel.Key{}, []channel.HTTPMounter{&mockMount{"/x", h}, &mockMount{"", h}, &mockMount{"/y", nil}, &mockMount{"/x", h}})
	if err == nil || !strings.Contains(err.Error(), `"/x" is already used`) {
		t.Errorf("Mount() = %v, want a duplicate", err)
	}
}

// ---- Serve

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
	started := make(chan struct{})
	s := serve(t, Config{}, func(app *API) {
		app.HTTP("GET /slow").Command(func(context.Context, gowuwu.NoInput) (string, gowuwu.NoErrors) {
			close(started)
			time.Sleep(150 * time.Millisecond)
			return "done", nil
		})
	})
	status, failed := s.get("/slow")
	<-started
	s.cancel()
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
		app.HTTP("GET /wait").Command(func(ctx context.Context, _ gowuwu.NoInput) (string, gowuwu.NoErrors) {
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
		app.HTTP("GET /stuck").Command(func(context.Context, gowuwu.NoInput) (string, gowuwu.NoErrors) {
			close(started)
			<-release // ignores ctx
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
	app := gowuwu.New(API{}, srv)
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
	b.Grow(128 << 10)
	putBuffer(b) // too big: dropped, not reused
	if again := getBuffer(); again.Cap() > 64<<10 {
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
		app.HTTP("GET /libros/{título}").Command(func(_ context.Context, in bookIn) (bookIn, gowuwu.NoErrors) {
			return in, nil
		})
		app.HTTP("GET /archivos/{ruta...}").Command(func(_ context.Context, in fileIn) (fileIn, gowuwu.NoErrors) {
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
	e.writeError(rec, gowuwu.ValidationErrors(gowuwu.FieldError{Field: "x", Message: "bad"}))
	wantStatus(t, rec, http.StatusBadRequest)
}

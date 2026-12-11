package web

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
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
	app := core.New(channel.Key{}, API{}, append([]core.Channel{srv}, extra...)...)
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

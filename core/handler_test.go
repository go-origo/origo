package core

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"

	"github.com/go-origo/origo/internal/channel"
)

func TestHandlerRegistrationAndRunRaw(t *testing.T) {
	type ctxKey struct{}
	type handlerTag string
	type mwInput struct {
		Tag    handlerTag `ext:"tag"`
		Header string     `http:"header=X-Req"`
	}

	type HandlerExt[S any] struct{ Ext[S] }
	type handlerApp struct {
		Core[handlerApp]
		HandlerExt[handlerApp]
	}

	app := New(channel.Key{}, handlerApp{}, &testChannel{name: "http"})
	app.Decorate("tag", handlerTag("v1"))
	raw := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("raw:" + r.URL.Path))
	})
	api := app.HTTP("/api").With(func(ctx context.Context, _ NoInput, next Next) NoErrors {
		return next(context.WithValue(ctx, ctxKey{}, "outer"))
	}).Branch()
	api.WithHTTP(func(ctx context.Context, in mwInput, next Next) Err[testUnauthorized] {
		if in.Header == "deny" {
			return testUnauthorized{}
		}
		SetResponseHeader(ctx, "X-Middleware", string(in.Tag))
		prev, _ := ctx.Value(ctxKey{}).(string)
		return next(context.WithValue(ctx, ctxKey{}, prev+":"+in.Header))
	}).HTTP("GET /files/{path...}").Set("public", true).
		Doc(Doc{Summary: "Files", OperationID: "serveFiles"}).
		Handler(raw)

	var hookSaw *Info
	app.OnBuild(func(info *Info) error {
		hookSaw = info
		return nil
	})
	requireBuild(t, app)

	if hookSaw == nil || hookSaw.RawHTTPHandler(channel.Key{}) == nil {
		t.Fatal("OnBuild did not observe RawHTTPHandler")
	}
	if hookSaw.In != reflect.TypeFor[NoInput]() || hookSaw.Out != reflect.TypeFor[NoOutput]() {
		t.Fatalf("In/Out = %v/%v, want NoInput/NoOutput", hookSaw.In, hookSaw.Out)
	}
	if hookSaw.Address("http") != "/api/files/{path...}" || hookSaw.Method("http") != "GET" {
		t.Fatalf("unexpected address %q / method %q", hookSaw.Address("http"), hookSaw.Method("http"))
	}
	if hookSaw.Doc.OperationID != "serveFiles" {
		t.Fatalf("Doc = %+v", hookSaw.Doc)
	}
	if pub, ok := hookSaw.Value("public"); !ok || pub != true {
		t.Fatalf("Value(public) = %v, %v", pub, ok)
	}
	var viewNames []string
	for name := range hookSaw.Views() {
		viewNames = append(viewNames, name)
	}
	if !slices.Equal(viewNames, []string{"", "http"}) {
		t.Fatalf("Views() = %v, want [\"\" \"http\"]", viewNames)
	}

	// Info.Run must reject raw commands safely.
	if _, err := hookSaw.Run(channel.Key{}, context.Background(), "http", channel.Request{}); err != Internal {
		t.Fatalf("Info.Run on raw handler = %v, want Internal", err)
	}

	// Info.RunRaw runs middlewares, resolvers, Current, and response headers before fn.
	rec := httptest.NewRecorder()
	err := hookSaw.RunRaw(channel.Key{}, context.Background(), "http", channel.Request{
		Outside: func(kind, name string) ([]string, bool) {
			if kind == "header" && name == "X-Req" {
				return []string{"ok"}, true
			}
			return nil, false
		},
		ResponseHeader: func(name, value string, add bool) {
			if add {
				rec.Header().Add(name, value)
			} else {
				rec.Header().Set(name, value)
			}
		},
	}, func(ctx context.Context) {
		if cur := Current(ctx); cur.Channel != "http" || cur.Command != hookSaw {
			t.Errorf("Current(ctx) = %+v", cur)
		}
		if got, _ := ctx.Value(ctxKey{}).(string); got != "outer:ok" {
			t.Errorf("ctx value = %q, want outer:ok", got)
		}
		AddResponseHeader(ctx, "X-Handler", "one")
		AddResponseHeader(ctx, "X-Handler", "two")
		hookSaw.RawHTTPHandler(channel.Key{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/files/a.txt", nil))
	})
	if err != nil {
		t.Fatalf("RunRaw = %v", err)
	}
	if rec.Code != http.StatusAccepted || rec.Body.String() != "raw:/api/files/a.txt" {
		t.Fatalf("response = %d %q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Middleware") != "v1" || !slices.Equal(rec.Header().Values("X-Handler"), []string{"one", "two"}) {
		t.Fatalf("headers = %v", rec.Header())
	}

	// Middleware failure translates to declared *core.Error.
	err = hookSaw.RunRaw(channel.Key{}, context.Background(), "http", channel.Request{
		Outside: func(string, string) ([]string, bool) { return []string{"deny"}, true },
	}, func(context.Context) { t.Fatal("fn ran after middleware denied") })
	if ExitCode(err) != 3 {
		t.Fatalf("denied RunRaw = %v, want unauthenticated", err)
	}

	// Panic inside fn translates to Internal.
	err = hookSaw.RunRaw(channel.Key{}, context.Background(), "http", channel.Request{}, func(context.Context) {
		panic("boom")
	})
	if err != Internal {
		t.Fatalf("panic RunRaw = %v, want Internal", err)
	}

	// RunRaw rejects unexposed channel and non-raw commands.
	if err := hookSaw.RunRaw(channel.Key{}, context.Background(), "cli", channel.Request{}, nil); err != Internal {
		t.Fatalf("RunRaw(cli) = %v, want Internal", err)
	}
	typedApp := New(channel.Key{}, App{}, &testChannel{name: "http"})
	typedApp.HTTP("GET /typed").Command(emptyCommand)
	requireBuild(t, typedApp)
	if err := typedApp.Commands()[0].RunRaw(channel.Key{}, context.Background(), "http", channel.Request{}, nil); err != Internal {
		t.Fatalf("RunRaw on typed command = %v, want Internal", err)
	}
}

func TestHandlerFastPathPanicAndMiddlewareSkip(t *testing.T) {
	app := New(channel.Key{}, App{}, &testChannel{name: "http"})
	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	app.HTTP("GET /fast").Handler(h)
	app.WithHTTP(func(context.Context, NoInput, Next) NoErrors {
		return nil // skips next(ctx)
	}).HTTP("GET /skip").Handler(h)
	requireBuild(t, app)

	cmds := app.Commands()
	if cmds[0].RawHTTPHandler(channel.Key{}) == nil {
		t.Fatal("missing RawHTTPHandler")
	}
	if err := cmds[0].RunRaw(channel.Key{}, context.Background(), "http", channel.Request{}, func(context.Context) {
		panic("fast path panic")
	}); err != Internal {
		t.Fatalf("fast path panic = %v, want Internal", err)
	}
	if err := cmds[1].RunRaw(channel.Key{}, context.Background(), "http", channel.Request{}, func(context.Context) {
		t.Fatal("should not execute fn")
	}); err != Internal {
		t.Fatalf("skipped next = %v, want Internal", err)
	}
}

func TestHandlerBuildValidation(t *testing.T) {
	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	var typedNil http.HandlerFunc

	app := New(channel.Key{}, App{}, &testChannel{name: "http"}, &testChannel{name: "cli"}, &testChannel{name: "mcp"}, &testChannel{name: "cron"})
	app.HTTP("GET /nil").Handler(nil)
	app.HTTP("GET /typed-nil").Handler(typedNil)
	app.Handler(h)
	app.HTTP("").Handler(h)
	app.HTTP("/no-method").Handler(h)
	app.HTTP("GET /cli").CLI("cli").Handler(h)
	app.HTTP("GET /mcp").MCP("mcp").Handler(h)
	app.HTTP("GET /cron").Cron("@hourly").Handler(h)
	app.HTTP("GET /bad/{}").Handler(h)
	app.HTTP("GET /dup/{id}/{id}").Handler(h)
	app.HTTP("GET /clash").Command(emptyCommand)
	app.HTTP("GET /clash").Handler(h)
	reused := app.HTTP("GET /reused")
	reused.Handler(h)
	reused.Handler(h)
	app.WithHTTP(func(context.Context, struct {
		Body string `json:"body" http:"body"`
	}, Next) NoErrors {
		return nil
	}).HTTP("GET /mw-body").Handler(h)

	err := app.Build()
	for _, want := range []string{
		"the handler is nil",
		"Handler requires HTTP",
		`HTTP("/no-method") isn't an address`,
		"Handler only supports HTTP, not CLI",
		"Handler only supports HTTP, not MCP",
		"Handler only supports HTTP, not CRON",
		"invalid HTTP path placeholder",
		"duplicate HTTP path placeholder",
		"already used at",
		"already closed",
		"GET cannot use a body field",
	} {
		requireError(t, err, want)
	}

	noHTTP := New(channel.Key{}, App{})
	noHTTP.HTTP("GET /raw").Handler(h)
	requireError(t, noHTTP.Build(), "doesn't have the channel HTTP")

	var unbuilt *Info
	if unbuilt.RawHTTPHandler(channel.Key{}) != nil {
		t.Fatal("nil Info returned non-nil RawHTTPHandler")
	}
	if err := unbuilt.RunRaw(channel.Key{}, context.Background(), "http", channel.Request{}, nil); err != Internal {
		t.Fatalf("nil Info RunRaw = %v, want Internal", err)
	}
	if errors.Is(err, errors.New("other")) {
		t.Fatal("unexpected error match")
	}
}

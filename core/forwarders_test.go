package core

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/openapi"
)

type optionKey struct{}

func forwarding[F any](useCore bool, onCore, onExt F) F {
	if useCore {
		return onCore
	}
	return onExt
}

func TestCoreForwarders(t *testing.T) {
	for _, useCore := range []bool{false, true} {
		name := "Ext"
		if useCore {
			name = "Core"
		}
		t.Run(name, func(t *testing.T) {
			testAddressForwarders(t, useCore)
			testMiddlewareForwarders(t, useCore)
			testChainForwarders(t, useCore)
			testRegistrationForwarders(t, useCore)
		})
	}
}

func testAddressForwarders(t *testing.T, useCore bool) {
	t.Helper()
	app := New(App{})
	opt := setting{optionKey{}, "set"}
	for _, tc := range []struct {
		channel, address string
		register         func(string) *App
	}{
		{"http", "POST /path", func(a string) *App {
			return forwarding(useCore, app.HTTP, app.Ext.HTTP)(a, HTTPOption{opt})
		}},
		{"cli", "send", func(a string) *App { return forwarding(useCore, app.CLI, app.Ext.CLI)(a, CLIOption{opt}) }},
		{"mcp", "send", func(a string) *App { return forwarding(useCore, app.MCP, app.Ext.MCP)(a, MCPOption{opt}) }},
		{"cron", "@daily", func(a string) *App {
			return forwarding(useCore, app.Cron, app.Ext.Cron)(a, CronOption{opt})
		}},
		{"ws", "event.send", forwarding(useCore, app.WS, app.Ext.WS)},
		{"grpc", "events.Service/Send", forwarding(useCore, app.GRPC, app.Ext.GRPC)},
		{"queue", "emails.welcome", func(a string) *App {
			return forwarding(useCore, app.Queue, app.Ext.Queue)(a, QueueOption{opt})
		}},
	} {
		chain := tc.register(tc.address)
		if len(chain.n.address) != 1 || chain.n.address[tc.channel] != tc.address {
			t.Errorf("%s forwarded to %v", tc.channel, chain.n.address)
		}
		if tc.channel != "ws" && tc.channel != "grpc" && chain.n.meta[optionKey{}] != "set" {
			t.Errorf("%s option not forwarded: meta %v", tc.channel, chain.n.meta)
		}
	}
}

func testMiddlewareForwarders(t *testing.T, useCore bool) {
	t.Helper()
	app := New(App{})
	for _, tc := range []struct {
		channel  string
		register func(func(context.Context, NoInput, Next) NoErrors) *App
	}{
		{"", forwarding(useCore, app.With[NoInput, list0], app.Ext.With[NoInput, list0])},
		{"http", forwarding(useCore, app.WithHTTP[NoInput, list0], app.Ext.WithHTTP[NoInput, list0])},
		{"cli", forwarding(useCore, app.WithCLI[NoInput, list0], app.Ext.WithCLI[NoInput, list0])},
		{"mcp", forwarding(useCore, app.WithMCP[NoInput, list0], app.Ext.WithMCP[NoInput, list0])},
		{"cron", forwarding(useCore, app.WithCron[NoInput, list0], app.Ext.WithCron[NoInput, list0])},
		{"ws", forwarding(useCore, app.WithWS[NoInput, list0], app.Ext.WithWS[NoInput, list0])},
		{"grpc", forwarding(useCore, app.WithGRPC[NoInput, list0], app.Ext.WithGRPC[NoInput, list0])},
		{"queue", forwarding(useCore, app.WithQueue[NoInput, list0], app.Ext.WithQueue[NoInput, list0])},
	} {
		want := errors.New("middleware marker")
		chain := tc.register(func(ctx context.Context, _ NoInput, next Next) NoErrors {
			return next(ctx)
		})
		if len(chain.n.middlewares) != 1 || chain.n.middlewares[0].channel != tc.channel {
			t.Fatalf("%q middleware forwarded to %v", tc.channel, chain.n.middlewares)
		}
		m := chain.n.middlewares[0]
		m.input = &inputPlan{isEmpty: true}
		if err := m.run(t.Context(), &call{}, func(context.Context) error { return want }); err != want {
			t.Errorf("%q middleware error = %v, want the original error", tc.channel, err)
		}
	}
}

func testChainForwarders(t *testing.T, useCore bool) {
	t.Helper()
	app := New(App{}, &testChannel{name: "http"})
	prefix := app.HTTP("/api")
	branch := forwarding(useCore, prefix.Branch, prefix.Ext.Branch)()
	chain := forwarding(useCore, branch.Chain, branch.Ext.Chain)(func(a *App) { a.HTTP("GET /value") })
	chain = forwarding(useCore, chain.Doc, chain.Ext.Doc)(Doc{Summary: "value"})
	chain = forwarding(useCore, chain.Set, chain.Ext.Set)("key", "value")
	chain = forwarding(useCore, chain.Before[NoInput, list0], chain.Ext.Before[NoInput, list0])(
		func(ctx context.Context, _ NoInput) (context.Context, NoErrors) { return ctx, nil },
	)
	chain = forwarding(useCore, chain.Timeout, chain.Ext.Timeout)(time.Second)
	cmd := forwarding(useCore, chain.Command[NoInput, int, list0], chain.Ext.Command[NoInput, int, list0])(
		func(context.Context, NoInput) (int, NoErrors) { return 7, nil },
	)
	raw := branch.HTTP("GET /raw")
	forwarding(useCore, raw.Handler, raw.Ext.Handler)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	subApp := New(App{}, &testChannel{name: "ws"})
	ev := Event[NoInput]("todo.created")
	subChain := subApp.WS("todo.created")
	forwarding(useCore, subChain.Subscribe[NoInput, NoOutput, list0], subChain.Ext.Subscribe[NoInput, NoOutput, list0])(
		ev,
		func(context.Context, NoInput) (NoOutput, NoErrors) { return NoOutput{}, nil },
	)
	onChain := forwarding(useCore, subApp.On, subApp.Ext.On)(ev)
	onChain.Command(func(context.Context, NoInput) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, subApp)
	if len(subApp.n.subs) != 1 || subApp.n.subs[0].Event != "todo.created" {
		t.Fatalf("subscriptions = %+v", subApp.n.subs)
	}
	if forwarding(useCore, subApp.Events, subApp.Ext.Events)() != subApp.n.shared.events {
		t.Fatal("Events() forwarder returned different pointer")
	}
	requireBuild(t, app)
	if got, err := cmd.Call(t.Context(), NoInput{}); err != nil || got != 7 {
		t.Fatalf("Call = %v, %v", got, err)
	}
	info := cmd.Info()
	if meta, ok := info.Value("key"); !ok || meta != "value" || info.Address("http") != "/api/value" || info.Doc.Summary != "value" {
		t.Fatalf("command address = %s, doc = %+v, metadata = %v", info.Address("http"), info.Doc, meta)
	}
	rawInfo := app.Commands()[1]
	if rawInfo.RawHTTPHandler(channel.Key{}) == nil || rawInfo.Address("http") != "/api/raw" {
		t.Fatalf("raw handler at %s = %v", rawInfo.Address("http"), rawInfo.RawHTTPHandler(channel.Key{}))
	}
}

func testRegistrationForwarders(t *testing.T, useCore bool) {
	t.Helper()
	type input struct {
		N int    `ext:"number"`
		S string `ext:"string"`
		V int    `json:"value" validate:"parity"`
	}
	app := New(App{})
	forwarding(useCore, app.Resolver[NoInput, int, list0], app.Ext.Resolver[NoInput, int, list0])(
		"number", func(context.Context, NoInput) (int, NoErrors) { return 4, nil },
	)
	forwarding(useCore, app.Decorate[string], app.Ext.Decorate[string])("string", "ok")
	forwarding(useCore, app.Type[time.Duration], app.Ext.Type[time.Duration])(Schema{Type: "string", Format: "duration"})
	forwarding(useCore, app.Rule[int], app.Ext.Rule[int])("parity", func(v int, _ string) error {
		if v != 1 {
			return errors.New("unexpected value")
		}
		return nil
	})
	var built *Info
	forwarding(useCore, app.OnBuild, app.Ext.OnBuild)(func(info *Info) error {
		built = info
		return nil
	})
	forwarding(useCore, app.OnOpenAPI, app.Ext.OnOpenAPI)(func(doc *openapi.Document) { doc.OpenAPI = "3.1.0" })
	cmd := app.Command(func(_ context.Context, in input) (string, NoErrors) {
		if in.N != 4 {
			return "", errors.New("wrong resolver value")
		}
		return in.S, nil
	})
	requireBuild(t, app)
	doc := &openapi.Document{}
	(&Built{s: app.n.shared}).EditOpenAPI(doc)
	if built != cmd.Info() || doc.OpenAPI != "3.1.0" || app.n.types[reflect.TypeFor[time.Duration]()].schema.Format != "duration" {
		t.Fatalf("registered hook and schema results = %v, %v, %v", built, doc.OpenAPI, app.n.types)
	}
	if got, err := cmd.Call(t.Context(), input{V: 1}); err != nil || got != "ok" {
		t.Fatalf("Call = %v, %v", got, err)
	}
	if _, err := cmd.Call(t.Context(), input{}); err == nil {
		t.Fatal("custom rule accepted invalid input")
	}
}

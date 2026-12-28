package core_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/observe"
	"github.com/go-origo/origo/internal/observetest"
	"github.com/go-origo/origo/web"
)

// newObservedApp returns an app with an HTTP channel and an observer.
func newObservedApp() (*core.App, *observetest.Recorder) {
	rec := &observetest.Recorder{}
	values := map[any]any{observe.Key{}: []observe.Observer{rec}}
	return boot.NewWith(core.App{}, values, nil, nil, web.New(web.Config{})), rec
}

func wantLines(t *testing.T, rec *observetest.Recorder, want ...string) {
	t.Helper()
	if got := rec.Take(); !slices.Equal(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

var errObserved = errors.New("boom")

func observedInner(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, errObserved
}

func observedStream(_ context.Context, _ core.NoInput, s *core.Stream[int]) core.NoErrors {
	return s.Send(1)
}

func observedRaw(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }

func TestObserveCommands(t *testing.T) {
	app, rec := newObservedApp()
	inner := app.Command(observedInner)
	outer := app.HTTP("GET /outer").With(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		return next(ctx)
	}).Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
		if _, err := inner.Call(ctx, core.NoInput{}); err != errObserved {
			t.Errorf("Call returned %v", err)
		}
		return core.NoOutput{}, nil
	})
	stream := app.HTTP("GET /stream").Stream(observedStream)
	app.HTTP("GET /raw").Handler(http.HandlerFunc(observedRaw))
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}

	// A command that is a function literal has the name of its address.
	if _, err := outer.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
	wantLines(t, rec,
		"> command GET /outer",
		"  > command core_test.observedInner",
		`  < command core_test.observedInner error="boom"`,
		"< command GET /outer",
	)

	for range stream.Call(t.Context(), core.NoInput{}) {
	}
	wantLines(t, rec, "> command core_test.observedStream", "< command core_test.observedStream")

	for path, name := range map[string]string{"/stream": "observedStream", "/raw": "observedRaw"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
		got := rec.Take()
		if want := "  < command core_test." + name + " channel=http"; len(got) != 4 || got[2] != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
}

func TestObservePanics(t *testing.T) {
	app, rec := newObservedApp()
	var cause any
	cmd := app.Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { panic(cause) })
	chain := app.With(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors { return next(ctx) }).
		Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { panic(cause) })
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*core.Command[core.NoInput, core.NoOutput]{cmd, chain} {
		cause = "boom"
		if _, err := c.Call(t.Context(), core.NoInput{}); err == nil {
			t.Error("the panic is not an error")
		}
		if got := rec.Take(); len(got) != 2 || !strings.Contains(got[1], "panic: boom") {
			t.Errorf("got %q, want the panic", got)
		}
		cause = http.ErrAbortHandler
		func() {
			defer func() {
				if p := recover(); p != http.ErrAbortHandler {
					t.Errorf("recovered %v, want http.ErrAbortHandler", p)
				}
			}()
			_, _ = c.Call(t.Context(), core.NoInput{})
		}()
		if got := rec.Take(); len(got) != 2 || !strings.HasSuffix(got[1], `error="net/http: abort Handler"`) {
			t.Errorf("got %q, want the abort", got)
		}
	}
}

type observedFailure struct{ core.NotFound[observedFailure] }

// TestErrorIdentityObserved is TestErrorIdentity for an app with an observer.
func TestErrorIdentityObserved(t *testing.T) {
	app, _ := newObservedApp()
	want := &observedFailure{}
	fail := func(context.Context, core.NoInput) (core.NoOutput, core.Err[observedFailure]) {
		return core.NoOutput{}, want
	}
	direct := app.Command(fail)
	chained := app.HTTP("GET /x").With(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		err := next(ctx)
		return err
	}).Command(fail)
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []*core.Command[core.NoInput, core.NoOutput]{direct, chained} {
		_, err := cmd.Call(t.Context(), core.NoInput{})
		if got, ok := errors.AsType[*observedFailure](err); !ok || got != want || err != error(want) {
			t.Errorf("Call returned %#v", err)
		}
		_, err = cmd.Info().CallJSON(channel.Key{}, t.Context(), nil, nil, nil)
		if !errors.Is(err, want) {
			t.Errorf("CallJSON returned %#v", err)
		}
	}
}

// An app without observers pays for one check: the context of the invocation
// stays the only allocation of a call.
func TestCallAllocatesNothingForObservers(t *testing.T) {
	app := boot.New(core.App{})
	cmd := app.Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if allocs := testing.AllocsPerRun(100, func() { _, _ = cmd.Call(ctx, core.NoInput{}) }); allocs > 1 {
		t.Errorf("%v allocations, want 1", allocs)
	}
}

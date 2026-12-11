package core

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/go-origo/origo/internal/channel"
)

type beforeMissing struct {
	NotFound[beforeMissing]
}

func TestBeforeChainOrderContextAndShortCircuit(t *testing.T) {
	type orderKey struct{}
	app := New(channel.Key{}, App{}, &testChannel{name: "http"})
	appendOrder := func(tag string) func(context.Context, NoInput) (context.Context, NoErrors) {
		return func(ctx context.Context, _ NoInput) (context.Context, NoErrors) {
			order, _ := ctx.Value(orderKey{}).(string)
			return context.WithValue(ctx, orderKey{}, order+tag+","), nil
		}
	}

	branch := app.Before(appendOrder("b1")).Branch()
	cmd := branch.Before(appendOrder("b2")).With(func(ctx context.Context, _ NoInput, next Next) NoErrors {
		order, _ := ctx.Value(orderKey{}).(string)
		return next(context.WithValue(ctx, orderKey{}, order+"mw1,"))
	}).Before(appendOrder("b3")).Before(appendOrder("b4")).HTTP("GET /order").Command(func(ctx context.Context, _ NoInput) (string, NoErrors) {
		order, _ := ctx.Value(orderKey{}).(string)
		return order + "cmd", nil
	})

	blockedCalled := false
	blocked := app.Before(func(context.Context, NoInput) (context.Context, Err[beforeMissing]) {
		return nil, beforeMissing{}
	}).HTTP("GET /blocked").Command(func(context.Context, NoInput) (NoOutput, NoErrors) {
		blockedCalled = true
		return NoOutput{}, nil
	})

	nilCtxCmd := app.Before(func(context.Context, NoInput) (context.Context, NoErrors) {
		return nil, nil
	}).Command(emptyCommand)

	requireBuild(t, app)

	got, err := cmd.Call(t.Context(), NoInput{})
	if err != nil || got != "b1,b2,mw1,b3,b4,cmd" {
		t.Fatalf("Call = %q, %v, want %q", got, err, "b1,b2,mw1,b3,b4,cmd")
	}
	gotRun, err := cmd.Info().Run(channel.Key{}, t.Context(), "http", channel.Request{})
	if err != nil || gotRun != "b1,b2,mw1,b3,b4,cmd" {
		t.Fatalf("Run = %v, %v, want %q", gotRun, err, "b1,b2,mw1,b3,b4,cmd")
	}
	if _, err := blocked.Call(t.Context(), NoInput{}); !errors.Is(err, beforeMissing{}) {
		t.Fatalf("blocked Call err = %v, want beforeMissing", err)
	}
	if _, err := blocked.Info().Run(channel.Key{}, t.Context(), "http", channel.Request{}); err == nil {
		t.Fatal("blocked Run err = nil, want declared error")
	} else if pe, ok := errors.AsType[*Error](err); !ok || pe.Code != "before_missing" {
		t.Fatalf("blocked Run err = %#v, want before_missing", err)
	}
	if blockedCalled {
		t.Fatal("command ran after Before hook failed")
	}
	if _, err := nilCtxCmd.Call(t.Context(), NoInput{}); err == nil || !strings.Contains(err.Error(), "nil context") {
		t.Fatalf("nil context err = %v", err)
	}
}

func TestBeforeInputValidationResolverAndPanic(t *testing.T) {
	type authIn struct {
		Token string `http:"header=X-Auth" validate:"required,min=3"`
	}
	type userKey struct{}
	type extIn struct {
		Who string `ext:"who"`
	}

	app := New(channel.Key{}, App{}, &testChannel{name: "http"})
	app.Resolver("who", func(_ context.Context, in authIn) (string, NoErrors) {
		return "user:" + in.Token, nil
	})

	direct := app.Before(func(ctx context.Context, in authIn) (context.Context, NoErrors) {
		return context.WithValue(ctx, userKey{}, in.Token), nil
	}).HTTP("POST /direct").Command(func(ctx context.Context, in struct {
		Name string `json:"name"`
	},
	) (string, NoErrors) {
		return ctx.Value(userKey{}).(string) + ":" + in.Name, nil
	})

	withExt := app.Before(func(ctx context.Context, in extIn) (context.Context, NoErrors) {
		return context.WithValue(ctx, userKey{}, in.Who), nil
	}).HTTP("POST /ext").Command(func(ctx context.Context, in extIn) (string, NoErrors) {
		return ctx.Value(userKey{}).(string) + "=" + in.Who, nil
	})

	panics := app.Before(func(context.Context, NoInput) (context.Context, NoErrors) {
		panic("before panic")
	}).Command(emptyCommand)

	app.Before(func(context.Context, NoInput) (context.Context, NoErrors) {
		panic(http.ErrAbortHandler)
	}).HTTP("GET /abort").Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	requireBuild(t, app)
	abort := app.Commands()[len(app.Commands())-1]

	if _, err := direct.Call(t.Context(), struct {
		Name string `json:"name"`
	}{Name: "nina"}); err == nil {
		t.Fatal("expected validation failure without Token")
	}
	if got, err := direct.Call(WithInput(t.Context(), authIn{Token: "tok"}), struct {
		Name string `json:"name"`
	}{Name: "nina"}); err != nil || got != "tok:nina" {
		t.Fatalf("direct Call = %q, %v", got, err)
	}
	if _, err := direct.Info().Run(channel.Key{}, t.Context(), "http", channel.Request{}); err == nil {
		t.Fatal("expected invalid input error for missing X-Auth header")
	}
	req := channel.Request{
		Outside: func(kind, name string) ([]string, bool) {
			if kind == "header" && name == "X-Auth" {
				return []string{"sec"}, true
			}
			return nil, false
		},
	}
	if got, err := withExt.Info().Run(channel.Key{}, t.Context(), "http", req); err != nil || got != "user:sec=user:sec" {
		t.Fatalf("withExt Run = %v, %v", got, err)
	}
	if _, err := panics.Call(t.Context(), NoInput{}); err == nil || !strings.Contains(err.Error(), "before panic") {
		t.Fatalf("panics Call = %v", err)
	}

	defer func() {
		if rec := recover(); rec != http.ErrAbortHandler {
			t.Fatalf("recover = %v, want http.ErrAbortHandler", rec)
		}
	}()
	_ = abort.RunRaw(channel.Key{}, t.Context(), "http", channel.Request{}, nil)
}

func TestBeforeBuildErrors(t *testing.T) {
	app := New(channel.Key{}, App{})
	app.Before[NoInput, list0](nil).Command(emptyCommand)
	err := app.Build()
	requireError(t, err, "the before hook is nil")
}

func TestBeforeRetryAfterAsyncPanic(t *testing.T) {
	type retryKey struct{}
	app := New(channel.Key{}, App{})
	attempts := 0
	cmd := app.With(func(ctx context.Context, _ NoInput, next Next) Err[beforeMissing] {
		result := make(chan error, 1)
		go func() { result <- next(ctx) }()
		if err := <-result; err == nil || !strings.Contains(err.Error(), "first attempt") {
			return beforeMissing{}
		}
		return next(context.WithValue(ctx, retryKey{}, true))
	}).Before(func(ctx context.Context, _ NoInput) (context.Context, NoErrors) {
		attempts++
		if ctx.Value(retryKey{}) == nil {
			panic("first attempt")
		}
		return ctx, nil
	}).Command(func(context.Context, NoInput) (int, NoErrors) { return attempts, nil })
	requireBuild(t, app)
	if got, err := cmd.Call(t.Context(), NoInput{}); err != nil || got != 2 {
		t.Fatalf("Call = %v, %v, want 2, nil", got, err)
	}
}

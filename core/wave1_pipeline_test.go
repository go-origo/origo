package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

func TestTextFloatsRejectNonfinite(t *testing.T) {
	type input struct {
		Small float32 `json:"small"`
		Large float64 `json:"large"`
	}
	app := New(channel.Key{}, App{}, &testChannel{name: "cli"})
	cmd := app.CLI("numbers").Command(func(_ context.Context, in input) (string, NoErrors) {
		return fmt.Sprint(in.Small, " ", in.Large), nil
	})
	requireBuild(t, app)
	for _, text := range []string{"NaN", "+Inf", "-Inf", "1.25"} {
		t.Run(text, func(t *testing.T) {
			req := channel.Request{Read: func(string) (channel.Raw, bool, error) {
				return channel.Raw{Text: []string{text}}, true, nil
			}}
			out, err := cmd.Info().Run(channel.Key{}, t.Context(), "cli", req)
			if text == "1.25" {
				if err != nil || out != "1.25 1.25" {
					t.Fatalf("got %v, %v", out, err)
				}
				return
			}
			got, ok := errors.AsType[*Error](err)
			if !ok || got.Code != "invalid_input" || len(got.Fields) != 2 {
				t.Fatalf("got %v, want both floats rejected", err)
			}
		})
	}
}

func TestBuiltinDecorationsAllowClientFields(t *testing.T) {
	type input struct {
		Version string `json:"version"`
		Max     int    `json:"max"`
		Server  string `ext:"version"`
		Limit   int    `ext:"max"`
	}
	app := New(channel.Key{}, App{})
	app.Decorate("version", "1.0")
	app.Decorate("max", 10)
	cmd := app.Command(func(_ context.Context, in input) (string, NoErrors) {
		return fmt.Sprintf("%s/%d %s/%d", in.Version, in.Max, in.Server, in.Limit), nil
	})
	requireBuild(t, app)
	out, err := cmd.Call(t.Context(), input{Version: "2.0", Max: 20})
	if err != nil || out != "2.0/20 1.0/10" {
		t.Fatalf("got %q, %v", out, err)
	}

	type user struct{}
	type pointerInput struct {
		User *user `json:"user"`
	}
	secured := New(channel.Key{}, App{})
	secured.Decorate("user", &user{})
	secured.Command(func(context.Context, pointerInput) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireError(t, secured.Build(), "only a resolver can give it")
}

type LockedExtension struct {
	Ext[lockedApp]
	State [1]struct{ once sync.Once }
}

type lockedApp struct {
	Core[lockedApp]
	LockedExtension
}

type SafeExtension struct {
	Ext[safeApp]
	State struct{ mu *sync.Mutex }
}

func (*SafeExtension) pointerMethod() {}
func (SafeExtension) valueMethod()    {}

type safeApp struct {
	Core[safeApp]
	SafeExtension
}

func TestExtensionCopySafetyAndCallerFrames(t *testing.T) {
	app := New(channel.Key{}, lockedApp{})
	err := app.Build()
	requireError(t, err, "LockedExtension contains State (once (sync.Once)) by value")
	requireError(t, err, "wave1_pipeline_test.go:")
	for _, typ := range []reflect.Type{
		reflect.TypeFor[sync.Mutex](), reflect.TypeFor[sync.RWMutex](), reflect.TypeFor[sync.WaitGroup](),
		reflect.TypeFor[sync.Map](), reflect.TypeFor[sync.Cond](), reflect.TypeFor[atomic.Int64](),
		reflect.TypeFor[atomic.Value](),
	} {
		if copyLockPath(typ, nil, nil) == "" {
			t.Errorf("%v was accepted by value", typ)
		}
	}

	safe := New(channel.Key{}, safeApp{})
	requireBuild(t, safe)
	for _, fn := range []any{(*SafeExtension).pointerMethod, SafeExtension.valueMethod} {
		name := runtime.FuncForPC(reflect.ValueOf(fn).Pointer()).Name()
		if !safe.Core.n.isInsideFrame(name) {
			t.Errorf("extension frame was not skipped: %s", name)
		}
	}
	for _, frame := range []string{"reflect.Value.Field", "iter.Pull", "runtime.goexit", modPath + "/cron.Test", modPath + "/ws.Test", modPath + "/grpc.Test"} {
		if !safe.Core.n.isInsideFrame(frame) {
			t.Errorf("framework frame was not skipped: %s", frame)
		}
	}
	if safe.Core.n.isInsideFrame(modPath + "/examples/todoapp.run") {
		t.Error("application frame was skipped")
	}
}

func TestRegistrationConflictsIdentifyPreviousSite(t *testing.T) {
	app := New(channel.Key{}, App{})
	rule := func(string, string) error { return nil }
	_, _, line, _ := runtime.Caller(0)
	app.Rule("duplicate", rule)
	app.Decorate("version", "1")
	app.Type[time.Duration](Schema{})
	app.Rule("duplicate", rule)
	app.Decorate("version", "2")
	app.Type[time.Duration](Schema{})
	err := app.Build()
	for i := range 3 {
		requireError(t, err, fmt.Sprintf("registered at wave1_pipeline_test.go:%d", line+1+i))
	}
}

func TestBuildPanicIncludesStackAndKeepsInfoIdentity(t *testing.T) {
	app := New(channel.Key{}, App{})
	cmd := app.Command(emptyCommand)
	var seen *Info
	app.OnBuild(func(info *Info) error {
		seen = info
		return nil
	})
	requireBuild(t, app)
	if seen != cmd.Info() || app.Commands()[0] != seen {
		t.Fatal("command Info changed identity")
	}

	failed := New(channel.Key{}, App{})
	failed.Command(emptyCommand)
	failed.OnBuild(func(*Info) error { panic("build hook failed") })
	err := failed.Build()
	requireError(t, err, "panic during Build: build hook failed")
	requireError(t, err, "runtime/debug.Stack")
}

type grpcTaggedFailure struct {
	Invalid[grpcTaggedFailure]
	Extra int `json:"extra" grpc:"field=2"`
}

func TestChannelErrorReservations(t *testing.T) {
	for _, code := range []string{"aborted", "bad_request", "unknown_method", "shutting_down", "busy"} {
		if !isReservedErrorCode(code) {
			t.Errorf("%q is available to user failures", code)
		}
	}
	app := New(channel.Key{}, App{})
	app.Command(func(context.Context, NoInput) (NoOutput, Err[grpcTaggedFailure]) { return NoOutput{}, nil })
	requireError(t, app.Build(), `grpc:"field=2"`)
}

type nestedValidationHook struct {
	err error
}

func (in *nestedValidationHook) Validate(context.Context) error { return in.err }

func TestNestedInvalidInputIsPrivate(t *testing.T) {
	type invalidInput struct {
		Name string `json:"name" validate:"required"`
	}
	app := New(channel.Key{}, App{}, &testChannel{name: "http"})
	inner := app.HTTP("POST /inner").Command(func(context.Context, invalidInput) (NoOutput, NoErrors) {
		return NoOutput{}, nil
	})
	var nested error
	outer := app.HTTP("GET /outer").Command(func(ctx context.Context, _ NoInput) (NoOutput, NoErrors) {
		_, nested = inner.Call(ctx, invalidInput{})
		return NoOutput{}, fmt.Errorf("nested call: %w", nested)
	})
	hook := app.HTTP("GET /hook").Command(func(context.Context, nestedValidationHook) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)
	_, direct := outer.Call(t.Context(), NoInput{})
	bad, ok := errors.AsType[*Error](direct)
	if !ok || bad.origin != inner.Info() || !errors.Is(direct, nested) || bad.Code != "invalid_input" {
		t.Fatalf("direct call lost nested validation error: %v", direct)
	}
	_, public := outer.Info().Run(channel.Key{}, t.Context(), "http", channel.Request{})
	if public != Internal {
		t.Fatalf("outer public error = %v", public)
	}
	_, public = inner.Info().Run(channel.Key{}, t.Context(), "http", channel.Request{})
	if publicError, ok := errors.AsType[*Error](public); !ok || publicError.Code != "invalid_input" || publicError.origin != inner.Info() {
		t.Fatalf("inner public error = %v", public)
	}
	hookErr := fmt.Errorf("from hook: %w", nested)
	_, err := hook.Call(t.Context(), nestedValidationHook{err: hookErr})
	if err != hookErr {
		t.Fatalf("validation hook lost nested error identity: %v", err)
	}
}

func TestCheckEmptyAfterMiddlewareAndResolvers(t *testing.T) {
	type input struct {
		Auth int `ext:"auth"`
	}
	var order []string
	var denied bool
	app := New(channel.Key{}, App{}, &testChannel{name: "http"})
	app.Resolver("auth", func(context.Context, NoInput) (int, NoErrors) {
		order = append(order, "resolver")
		return 1, nil
	})
	cmd := app.With(func(ctx context.Context, _ NoInput, next Next) NoErrors {
		order = append(order, "middleware")
		if denied {
			return errors.New("denied")
		}
		return next(ctx)
	}).HTTP("POST /").Command(func(context.Context, input) (NoOutput, NoErrors) {
		order = append(order, "command")
		return NoOutput{}, nil
	})
	normal := app.HTTP("POST /with-input").Command(func(context.Context, struct {
		Value string `json:"value"`
	}) (NoOutput, NoErrors) {
		return NoOutput{}, nil
	})
	requireBuild(t, app)
	req := channel.Request{CheckEmpty: func() error {
		order = append(order, "check")
		return ValidationErrors(FieldError{"extra", "is not a known field"})
	}}
	_, err := cmd.Info().Run(channel.Key{}, t.Context(), "http", req)
	requireError(t, err, "extra")
	if !slices.Equal(order, []string{"middleware", "resolver", "check"}) {
		t.Fatalf("order = %v", order)
	}
	order, denied = nil, true
	if _, err := cmd.Info().Run(channel.Key{}, t.Context(), "http", req); err != Internal || !slices.Equal(order, []string{"middleware"}) {
		t.Fatalf("denied call ran %v and returned %v", order, err)
	}
	if _, err := normal.Info().Run(channel.Key{}, t.Context(), "http", req); err != nil {
		t.Fatalf("normal input triggered CheckEmpty: %v", err)
	}
}

func TestNestedCallCannotWriteOuterResponseHeaders(t *testing.T) {
	app := New(channel.Key{}, App{}, &testChannel{name: "http"})
	inner := app.Command(func(ctx context.Context, _ NoInput) (NoOutput, NoErrors) {
		SetResponseHeader(ctx, "X-Nested", "1")
		return NoOutput{}, nil
	})
	outer := app.HTTP("GET /").Command(func(ctx context.Context, in NoInput) (NoOutput, NoErrors) {
		if _, err := inner.Call(ctx, in); err != nil {
			return NoOutput{}, err
		}
		SetResponseHeader(ctx, "X-Outer", "1")
		return NoOutput{}, nil
	})
	requireBuild(t, app)
	var headers []string
	req := channel.Request{ResponseHeader: func(name, _ string, _ bool) { headers = append(headers, name) }}
	if _, err := outer.Info().Run(channel.Key{}, t.Context(), "http", req); err != nil || !slices.Equal(headers, []string{"X-Outer"}) {
		t.Fatalf("got headers %v, error %v", headers, err)
	}
}

func TestAbortHandlerPanicPassesThroughPipeline(t *testing.T) {
	for _, useMiddleware := range []bool{false, true} {
		t.Run(fmt.Sprint("middleware=", useMiddleware), func(t *testing.T) {
			app := New(channel.Key{}, App{}, &testChannel{name: "http"})
			chain := app.HTTP("GET /")
			if useMiddleware {
				chain = chain.With(passThrough)
			}
			chain.Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			requireBuild(t, app)
			defer func() {
				if got := recover(); got != http.ErrAbortHandler {
					t.Errorf("panic = %v, want http.ErrAbortHandler", got)
				}
			}()
			_ = app.Commands()[0].RunRaw(channel.Key{}, t.Context(), "http", channel.Request{}, func(context.Context) {
				panic(http.ErrAbortHandler)
			})
		})
	}
}

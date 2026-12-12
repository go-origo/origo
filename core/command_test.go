package core

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

func TestMiddlewareRetryAndCompletion(t *testing.T) {
	sentinel := errors.New("retry")
	for _, tc := range []struct {
		name string
		mw   func(context.Context, NoInput, Next) NoErrors
		want int
		err  string
	}{
		{"retry", func(ctx context.Context, _ NoInput, next Next) NoErrors {
			if err := next(ctx); !errors.Is(err, sentinel) {
				return fmt.Errorf("unexpected first error: %v", err)
			}
			return next(ctx)
		}, 42, ""},
		{"skip", func(context.Context, NoInput, Next) NoErrors { return nil }, 0, "without completing"},
		{"swallow", func(ctx context.Context, _ NoInput, next Next) NoErrors { _ = next(ctx); return nil }, 0, "without completing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := New(App{})
			attempts := 0
			cmd := app.With(tc.mw).Command(func(context.Context, NoInput) (int, NoErrors) {
				attempts++
				if attempts == 1 {
					return 99, sentinel
				}
				return 42, nil
			})
			requireBuild(t, app)
			out, err := cmd.Call(context.Background(), NoInput{})
			if tc.err != "" {
				requireError(t, err, tc.err)
			} else if err != nil {
				t.Fatal(err)
			}
			if out != tc.want {
				t.Fatalf("out = %d, want %d", out, tc.want)
			}
		})
	}
}

func TestMiddlewareConcurrentNextAndSpill(t *testing.T) {
	app := New(App{})
	started, release := make(chan struct{}), make(chan struct{})
	chain := app.With(func(ctx context.Context, _ NoInput, next Next) NoErrors {
		first := make(chan error, 1)
		go func() { first <- next(ctx) }()
		<-started
		err := next(ctx)
		close(release)
		if firstErr := <-first; firstErr != nil {
			return firstErr
		}
		if err == nil || !strings.Contains(err.Error(), "concurrent next() calls are not supported") {
			return fmt.Errorf("second next: %v", err)
		}
		return nil
	})
	for range 10 {
		chain = chain.With(passThrough)
	}
	// Block the deepest step while the outer step tries a second Next.
	cmd := chain.Command(func(context.Context, NoInput) (NoOutput, NoErrors) {
		close(started)
		<-release
		return NoOutput{}, nil
	})
	requireBuild(t, app)
	if _, err := cmd.Call(context.Background(), NoInput{}); err != nil {
		t.Fatal(err)
	}
}

type nextTestKey struct{}

func TestCommandAndMiddlewarePanicRecovery(t *testing.T) {
	app := New(App{})
	cmd := app.With(func(ctx context.Context, _ NoInput, next Next) NoErrors {
		err := next(ctx)
		if err == nil || !strings.Contains(err.Error(), "panic: inner panic") {
			return fmt.Errorf("first next = %v", err)
		}
		return next(context.WithValue(ctx, nextTestKey{}, true))
	}).With(func(ctx context.Context, _ NoInput, next Next) NoErrors {
		if ctx.Value(nextTestKey{}) == nil {
			panic("inner panic")
		}
		return next(ctx)
	}).Command(emptyCommand)
	panics := app.Command(func(context.Context, NoInput) (int, NoErrors) { panic("terminal panic") })
	requireBuild(t, app)
	if _, err := cmd.Call(context.Background(), NoInput{}); err != nil {
		t.Fatal(err)
	}
	if out, err := panics.Call(context.Background(), NoInput{}); out != 0 {
		t.Fatalf("panicking command returned %d, %v", out, err)
	} else {
		requireError(t, err, "terminal panic")
	}
}

func TestResolverMemoizationAndPanic(t *testing.T) {
	type token struct{ ID int }
	type secured struct {
		Token token `ext:"main"`
	}
	app := New(App{})
	for i := range 5 {
		app.Resolver(fmt.Sprintf("unused%d", i), func(context.Context, NoInput) (token, NoErrors) { return token{}, nil })
	}
	var calls atomic.Int32
	app.Resolver("main", func(ctx context.Context, _ NoInput) (token, NoErrors) {
		calls.Add(1)
		if ctx.Value(nextTestKey{}) != nil {
			panic("resolver failure")
		}
		return token{ID: 7}, nil
	})
	cmd := app.With(func(ctx context.Context, in secured, next Next) NoErrors {
		if in.Token.ID != 7 {
			return errors.New("unresolved middleware input")
		}
		if err := next(ctx); err != nil {
			return err
		}
		return next(ctx)
	}).Command(func(_ context.Context, in secured) (int, NoErrors) { return in.Token.ID, nil })
	failed := app.With(func(ctx context.Context, _ NoInput, next Next) NoErrors {
		first := next(ctx)
		second := next(ctx)
		if first == nil || second == nil || first == second {
			return errors.New("resolver did not retry after its panic")
		}
		return first
	}).Command(func(_ context.Context, in secured) (int, NoErrors) { return in.Token.ID, nil })
	requireBuild(t, app)
	for range 2 {
		out, err := cmd.Call(context.Background(), secured{Token: token{ID: 99}})
		if out != 7 || err != nil {
			t.Fatalf("Call = %v, %v", out, err)
		}
	}
	_, err := failed.Call(context.WithValue(context.Background(), nextTestKey{}, true), secured{})
	requireError(t, err, "resolver failure")
	if n := calls.Load(); n != 4 {
		t.Fatalf("resolver ran %d times, want 4", n)
	}
	if !app.Commands()[0].UsesExt("main", reflect.TypeFor[token]()) {
		t.Fatal("base view lost resolver")
	}
}

func TestUnusedResolverValidation(t *testing.T) {
	type a int
	type b int
	type needA struct {
		A a `ext:"a"`
	}
	type needB struct {
		B b `ext:"b"`
	}
	app := New(App{})
	app.Resolver("a", func(context.Context, needB) (a, NoErrors) { return 0, nil })
	app.Resolver("b", func(context.Context, needA) (b, NoErrors) { return 0, nil })
	app.Resolver("unused", func(context.Context, int) (bool, NoErrors) { return false, nil })
	err := app.Build()
	requireError(t, err, "resolver cycle")
	requireError(t, err, "input int must be a struct")
}

type resolverIdentity struct{ ID int }

type transformInput struct {
	Title    string           `json:"title" validate:"required,min=2,max=5"`
	Age      int              `json:"age" validate:"omitempty,min=18"`
	Delay    time.Duration    `json:"delay"`
	Identity resolverIdentity `ext:"auth"`
}

func (in *transformInput) InTransform(context.Context) error {
	if in.Identity.ID != 7 {
		return errors.New("resolver must run before transform")
	}
	in.Title = strings.TrimSpace(in.Title)
	in.Identity.ID = 99
	return nil
}

func TestInputTransformValidationAndJSON(t *testing.T) {
	app := New(App{}, &testChannel{name: "http"})
	app.Resolver("auth", func(context.Context, NoInput) (resolverIdentity, NoErrors) { return resolverIdentity{7}, nil })
	app.HTTP("POST /").Command(func(_ context.Context, in transformInput) (transformInput, NoErrors) { return in, nil })
	requireBuild(t, app)
	info := app.Commands()[0]
	view, _ := info.For("http")
	for _, tc := range []struct {
		name, body string
		fields     []string
	}{
		{"valid", `{"title":"  πx ","delay":"3s"}`, nil},
		{"required", `{"title":"   "}`, []string{"title"}},
		{"bounds", `{"title":"abcdef","age":17}`, []string{"title", "age"}},
		{"unknown", `{"title":"ok","extra":0}`, []string{"extra"}},
		{"malformed", `null`, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read, readErr := ReadJSON(channel.Key{}, []byte(tc.body), view.Fields)
			if readErr != nil {
				read = func(string) (channel.Raw, bool, error) { return channel.Raw{}, false, readErr }
			}
			out, err := info.Run(channel.Key{}, context.Background(), "http", channel.Request{Read: read})
			if tc.fields == nil {
				if err != nil || out != (transformInput{Title: "πx", Delay: 3 * time.Second, Identity: resolverIdentity{7}}) {
					t.Fatalf("Run = %#v, %v", out, err)
				}
				return
			}
			failed, ok := errors.AsType[*Error](err)
			if !ok || failed.Code != "invalid_input" {
				t.Fatalf("expected invalid input, got %v", err)
			}
			var fields []string
			for _, f := range failed.Fields {
				fields = append(fields, f.Field)
			}
			if !slices.Equal(fields, tc.fields) {
				t.Fatalf("invalid fields %v, want %v", fields, tc.fields)
			}
		})
	}
}

func TestResolverRunsBeforeChannelReads(t *testing.T) {
	type principal struct{}
	type secured struct {
		Principal principal `ext:"auth"`
		Text      string    `json:"text"`
	}
	app := New(App{}, &testChannel{name: "http"})
	app.Resolver("auth", func(context.Context, NoInput) (principal, Err[testUnauthorized]) {
		return principal{}, testUnauthorized{}
	})
	app.HTTP("POST /").Command(func(context.Context, secured) (NoOutput, NoErrors) {
		t.Error("ran command after auth failed")
		return NoOutput{}, nil
	})
	requireBuild(t, app)
	req := channel.Request{Read: func(string) (channel.Raw, bool, error) {
		t.Error("read input after auth failed")
		return channel.Raw{}, false, nil
	}}
	_, err := app.Commands()[0].Run(channel.Key{}, context.Background(), "http", req)
	if ExitCode(err) != 3 {
		t.Fatalf("Run returned %v, want an unauthenticated error", err)
	}
}

func TestNestedResolverForging(t *testing.T) {
	type token struct {
		ID int `json:"id"`
	}
	type nested struct {
		Token map[string][]*token `json:"token"`
	}
	type input struct {
		Value nested `json:"value"`
	}
	app := New(App{})
	app.Resolver("auth", func(context.Context, NoInput) (token, NoErrors) { return token{}, nil })
	app.Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireError(t, app.Build(), "only a resolver can give it")
}

func TestWithInputIsolationAndPrecedence(t *testing.T) {
	type extra struct {
		Value  int    `json:"value"`
		Secret string `json:"secret"`
	}
	type mainInput struct {
		Value int `json:"value"`
	}
	app := New(App{})
	type secretKey struct{}
	inner := app.With(func(ctx context.Context, in extra, next Next) NoErrors {
		return next(context.WithValue(ctx, secretKey{}, in.Secret))
	}).Command(func(ctx context.Context, _ NoInput) (string, NoErrors) {
		return ctx.Value(secretKey{}).(string), nil
	})
	outer := app.With(func(ctx context.Context, in extra, next Next) NoErrors {
		if in.Value != 7 || in.Secret != "outer" {
			return fmt.Errorf("unexpected middleware input %#v", in)
		}
		return next(ctx)
	}).Command(func(ctx context.Context, in mainInput) (int, NoErrors) {
		if secret, err := inner.Call(ctx, NoInput{}); err != nil || secret != "" {
			return 0, fmt.Errorf("nested Call returned %q, %v", secret, err)
		}
		if secret, err := inner.Call(WithInput(ctx, extra{Secret: "re-attached"}), NoInput{}); err != nil || secret != "re-attached" {
			return 0, fmt.Errorf("nested Call with explicit input returned %q, %v", secret, err)
		}
		return in.Value, nil
	})
	requireBuild(t, app)
	ctx := WithInput(WithInput(context.Background(), extra{Secret: "older"}), extra{Value: 99, Secret: "outer"})
	if out, err := outer.Call(ctx, mainInput{7}); err != nil || out != 7 {
		t.Fatalf("Call = %v, %v", out, err)
	}
}

func TestSchemasAndCustomRule(t *testing.T) {
	type node struct {
		Child *node         `json:"child,omitempty"`
		Delay time.Duration `json:"delay"`
	}
	type input struct {
		Node  node   `json:"node"`
		Title string `json:"title" validate:"required,min=2,lower"`
	}
	cli := &testChannel{name: "cli"}
	app := New(App{}, cli)
	app.Rule("lower", func(s string, _ string) error {
		if strings.ToLower(s) != s {
			return errors.New("must be lowercase")
		}
		return nil
	})
	cmd := app.CLI("tree").Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)
	view, _ := app.Commands()[0].For("cli")
	s := cli.built.Schemas("#/components/schemas/")
	obj := s.Object(view.Fields)
	named := s.Named()
	if obj.Properties["node"].Ref != "#/components/schemas/node" || len(named) != 1 || named["node"].Properties["delay"].Example != "1m30s" {
		t.Fatalf("unexpected object or named schema: %#v, %#v", obj, named)
	}
	if min := obj.Properties["title"].MinLength; min == nil || *min != 2 || !slices.Equal(obj.Required, []string{"title"}) {
		t.Fatalf("title did not retain schema validation: %#v", obj)
	}
	_, err := cmd.Call(context.Background(), input{Title: "UPPER"})
	requireError(t, err, "must be lowercase")
}

func TestRetryResolverFailureAndCLIConfirmation(t *testing.T) {
	type input struct {
		Token int `ext:"token"`
	}
	transient := errors.New("temporary resolver failure")
	refusal := errors.New("declined")
	for _, confirmErr := range []error{nil, refusal} {
		app := New(App{}, &testChannel{name: "cli"})
		var resolves, confirms, commands int
		app.Resolver("token", func(context.Context, NoInput) (int, NoErrors) {
			resolves++
			if resolves == 1 {
				return 0, transient
			}
			return 42, nil
		})
		cmd := app.WithCLI(func(ctx context.Context, _ NoInput, next Next) NoErrors {
			if err := next(ctx); err != transient {
				t.Errorf("first attempt = %v, want resolver failure", err)
			}
			if err := next(ctx); err != confirmErr {
				t.Errorf("second attempt = %v, want %v", err, confirmErr)
			}
			return next(ctx)
		}).CLI("retry").Command(func(_ context.Context, in input) (int, NoErrors) {
			commands++
			return in.Token, nil
		})
		requireBuild(t, app)
		got, err := cmd.Info().Run(channel.Key{}, t.Context(), "cli", channel.Request{
			Confirm: func(string) error {
				confirms++
				return confirmErr
			},
			OnRawError: func(got error) {
				if got != confirmErr {
					t.Errorf("raw error = %v, want %v", got, confirmErr)
				}
			},
		})
		if resolves != 2 || confirms != 1 {
			t.Fatalf("resolver calls = %d, confirmations = %d", resolves, confirms)
		}
		if confirmErr == nil {
			if err != nil || got != 42 || commands != 2 {
				t.Fatalf("Run = %v, %v, command calls = %d", got, err, commands)
			}
		} else if err == nil || commands != 0 {
			t.Fatalf("Run = %v, %v after refusal, command calls = %d", got, err, commands)
		}
	}
}

type testDirectTransformInput struct {
	Name string `json:"name" validate:"required,min=2"`
}

func (in *testDirectTransformInput) InTransform(context.Context) error {
	in.Name = strings.TrimSpace(in.Name)
	return nil
}

func (in *testDirectTransformInput) Validate(context.Context) error {
	if in.Name == "forbidden" {
		return FieldError{Field: "name", Message: "is forbidden"}
	}
	return nil
}

func TestDirectCallFastPathAndHooks(t *testing.T) {
	app := New(App{})
	inner := app.With(func(ctx context.Context, in struct {
		Tag string `json:"tag"`
	}, next Next) NoErrors {
		if in.Tag != "" {
			return fmt.Errorf("leaked tag %q", in.Tag)
		}
		return next(ctx)
	}).Command(emptyCommand)
	outer := app.Command(func(ctx context.Context, _ NoInput) (NoOutput, NoErrors) {
		_, err := inner.Call(ctx, NoInput{})
		return NoOutput{}, err
	})
	validated := app.Command(func(_ context.Context, in testDirectTransformInput) (string, NoErrors) {
		if in.Name == "panic" {
			panic("boom")
		}
		return in.Name, nil
	})
	requireBuild(t, app)

	// Direct Call must isolate caller WithInput from nested Call.
	ctx := WithInput(t.Context(), struct {
		Tag string `json:"tag"`
	}{Tag: "leaked"})
	if _, err := outer.Call(ctx, NoInput{}); err != nil {
		t.Fatalf("outer direct Call leaked WithInput: %v", err)
	}

	if got, err := validated.Call(t.Context(), testDirectTransformInput{Name: "  ok  "}); err != nil || got != "ok" {
		t.Fatalf("validated Call = %q, %v", got, err)
	}
	if _, err := validated.Call(t.Context(), testDirectTransformInput{Name: " x "}); err == nil {
		t.Fatal("expected min validation error after trim")
	}
	if _, err := validated.Call(t.Context(), testDirectTransformInput{Name: "forbidden"}); err == nil {
		t.Fatal("expected Validate hook error")
	}
	if _, err := validated.Call(t.Context(), testDirectTransformInput{Name: "panic"}); err == nil || !strings.Contains(err.Error(), "panic: boom") {
		t.Fatalf("direct Call panic = %v", err)
	}
}

func TestResolverInterfacePointerAndDecorateSpecializations(t *testing.T) {
	type iface interface{ marker() }
	type token struct {
		Name string `json:"name"`
	}
	type ptrTarget struct{ v int }
	type allExt struct {
		PtrVal      *ptrTarget `ext:"ptr_val"`
		PtrNil      *ptrTarget `ext:"ptr_nil"`
		IfaceVal    iface      `ext:"iface_val"`
		IfaceNil    iface      `ext:"iface_nil"`
		IfaceInVal  iface      `ext:"iface_in_val"`
		IfaceInNil  iface      `ext:"iface_in_nil"`
		DecVal      int        `ext:"dec_val"`
		DecIfaceNil iface      `ext:"dec_iface_nil"`
	}
	app := New(App{})
	app.Resolver("ptr_val", func(context.Context, NoInput) (*ptrTarget, NoErrors) { return &ptrTarget{v: 7}, nil })
	app.Resolver("ptr_nil", func(context.Context, NoInput) (*ptrTarget, NoErrors) { return nil, nil })
	app.Resolver("iface_val", func(context.Context, NoInput) (iface, NoErrors) { return &testIfaceImpl{id: 9}, nil })
	app.Resolver("iface_nil", func(context.Context, NoInput) (iface, NoErrors) { return nil, nil })
	app.Resolver("iface_in_val", func(_ context.Context, in token) (iface, NoErrors) {
		if in.Name == "nil" {
			return nil, nil
		}
		return &testIfaceImpl{id: len(in.Name)}, nil
	})
	app.Resolver("iface_in_nil", func(_ context.Context, _ token) (iface, NoErrors) { return nil, nil })
	app.Decorate("dec_val", 42)
	app.Decorate[iface]("dec_iface_nil", nil)

	cmd := app.Command(func(_ context.Context, in allExt) (allExt, NoErrors) { return in, nil })
	requireBuild(t, app)

	got, err := cmd.Call(WithInput(t.Context(), token{Name: "abc"}), allExt{
		PtrNil:      &ptrTarget{v: 99},
		IfaceNil:    &testIfaceImpl{id: 99},
		IfaceInNil:  &testIfaceImpl{id: 99},
		DecIfaceNil: &testIfaceImpl{id: 99},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.PtrVal == nil || got.PtrVal.v != 7 || got.PtrNil != nil ||
		got.IfaceVal == nil || got.IfaceNil != nil ||
		got.IfaceInVal == nil || got.IfaceInNil != nil ||
		got.DecVal != 42 || got.DecIfaceNil != nil {
		t.Fatalf("unexpected resolved values: %#v", got)
	}
}

type testIfaceImpl struct{ id int }

func (*testIfaceImpl) marker() {}

func TestNamedScalarResolvers(t *testing.T) {
	type user string
	type level int8
	type id uint64
	type active bool
	type input struct {
		User   user   `ext:"user"`
		Level  level  `ext:"level"`
		ID     id     `ext:"id"`
		Active active `ext:"active"`
	}
	want := input{"Ada", -128, 1<<64 - 1, true}
	app := New(App{})
	app.Resolver("user", func(context.Context, NoInput) (user, NoErrors) { return want.User, nil })
	app.Resolver("level", func(context.Context, NoInput) (level, NoErrors) { return want.Level, nil })
	app.Decorate("id", want.ID)
	app.Decorate("active", want.Active)
	cmd := app.Command(func(_ context.Context, in input) (input, NoErrors) { return in, nil })
	requireBuild(t, app)
	if got, err := cmd.Call(t.Context(), input{}); err != nil || got != want {
		t.Fatalf("got %+v, %v, want %+v", got, err, want)
	}
}

func TestDecorateScalarAsInterface(t *testing.T) {
	type input struct {
		Value any `ext:"value"`
	}
	app := New(App{})
	app.Decorate[any]("value", "Ada")
	cmd := app.Command(func(_ context.Context, in input) (string, NoErrors) {
		return in.Value.(string), nil
	})
	requireBuild(t, app)
	if got, err := cmd.Call(t.Context(), input{}); err != nil || got != "Ada" {
		t.Fatalf("got %q, %v", got, err)
	}
}

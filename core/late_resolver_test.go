package core

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/go-origo/origo/internal/channel"
)

// token is what a late resolver hands to a command: the function that looks it up.
type token func(context.Context) (string, error)

type lateInput struct {
	Name string `validate:"required" json:"name"`
}

var errLate = errors.New("down")

func (in lateInput) Validate(context.Context) error {
	if in.Name == "down" {
		return errLate
	}
	return nil
}

func lateToken(app *App, bound *int) {
	LateResolver(channel.Key{}, app, "token", func(bind func(context.Context) (lateInput, error)) token {
		return func(ctx context.Context) (string, error) {
			*bound++
			in, err := bind(ctx)
			return in.Name, err
		}
	})
}

func TestLateResolver(t *testing.T) {
	bound := 0
	app := New(App{})
	lateToken(app, &bound)
	var look bool
	var got string
	var gotErr error
	app.Resolver("user", func(ctx context.Context, in struct {
		Token token `ext:"token"`
	}) (string, NoErrors) {
		if look {
			got, gotErr = in.Token(ctx)
		}
		return got, nil
	})
	type input struct {
		User string `ext:"user"`
	}
	cmd := app.Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)
	// The zero input lacks the required name, which a Resolver would report.
	info := app.Commands()[0]
	if err := info.CheckZeroInput(channel.Key{}, ""); err != nil {
		t.Errorf("CheckZeroInput = %v", err)
	}
	call := func(ctx context.Context) {
		t.Helper()
		if _, err := cmd.Call(ctx, input{}); err != nil {
			t.Fatalf("Call = %v", err)
		}
	}
	call(t.Context())
	if bound != 0 {
		t.Error("the input was bound before anybody asked for it")
	}
	look = true
	call(t.Context())
	if e, ok := errors.AsType[*Error](gotErr); !ok || e.Category != CategoryInvalid {
		t.Errorf("an input that does not bind = %v, want an invalid input the resolver decides on", gotErr)
	}
	call(WithInput(t.Context(), lateInput{Name: "ana"}))
	if got != "ana" || gotErr != nil {
		t.Errorf("token = %q, %v", got, gotErr)
	}
	call(WithInput(t.Context(), lateInput{Name: "down"}))
	if !errors.Is(gotErr, errLate) {
		t.Errorf("err = %v, want the error of Validate", gotErr)
	}
}

func TestLateResolverTwice(t *testing.T) {
	bound := 0
	app := New(App{})
	lateToken(app, &bound)
	lateToken(app, &bound)
	app.Command(emptyCommand)
	requireError(t, app.Build(), `only one can give ext:"token"`)
}

func TestBeforeResolving(t *testing.T) {
	var order []string
	var fail error
	app := New(App{})
	app.Resolver("user", func(context.Context, NoInput) (string, NoErrors) {
		order = append(order, "resolver")
		return "ana", fail
	})
	BeforeResolving[string](channel.Key{}, app, "user", func(ctx context.Context, resolve func(context.Context) (bool, error)) (context.Context, error) {
		used, err := resolve(ctx)
		if used {
			order = append(order, "used")
		}
		return ctx, err
	})
	// core.New has no Setup, whose open chains Build adopts.
	app.n.setupNodes = len(app.n.nodes)
	middleware := func(ctx context.Context, _ NoInput, next Next) NoErrors {
		order = append(order, "middleware")
		err := next(ctx)
		return err
	}
	type input struct {
		User string `ext:"user"`
	}
	takes := app.With(middleware).Command(func(_ context.Context, in input) (NoOutput, NoErrors) {
		order = append(order, in.User)
		return NoOutput{}, nil
	})
	ignores := app.With(middleware).Command(emptyCommand)
	requireBuild(t, app)
	check := func(err, want error, steps ...string) {
		t.Helper()
		if !errors.Is(err, want) || !slices.Equal(order, steps) {
			t.Errorf("ran %q, %v, want %q, %v", order, err, steps, want)
		}
		order = nil
	}
	_, err := takes.Call(t.Context(), input{})
	check(err, nil, "resolver", "used", "middleware", "ana") // resolved once
	_, err = ignores.Call(t.Context(), NoInput{})
	check(err, nil, "middleware")
	fail = errLate
	_, err = takes.Call(t.Context(), input{})
	check(err, errLate, "resolver", "used")
}

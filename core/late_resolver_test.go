package core

import (
	"context"
	"errors"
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

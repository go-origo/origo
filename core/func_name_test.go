package core

import (
	"context"
	"net/http"
	"testing"

	"github.com/go-origo/origo/internal/channel"
)

type funcNameService struct{}

func (*funcNameService) Create(context.Context, NoInput) (NoOutput, NoErrors) {
	return NoOutput{}, nil
}

func (funcNameService) Get(context.Context, NoInput) (NoOutput, NoErrors) { return NoOutput{}, nil }

func funcNameGeneric[T any](context.Context, NoInput) (NoOutput, NoErrors) { return NoOutput{}, nil }

func funcNameStream(context.Context, NoInput, *Stream[int]) NoErrors { return nil }

type funcNameHandler struct{}

func (funcNameHandler) ServeHTTP(http.ResponseWriter, *http.Request) {}

func funcNameRaw(http.ResponseWriter, *http.Request) {}

func TestInfoFunc(t *testing.T) {
	const pkg = "github.com/go-origo/origo/core."
	svc := &funcNameService{}
	app := New(App{}, &testChannel{name: "cli"}, &testChannel{name: "http"})
	app.CLI("a").Command(svc.Create)
	app.CLI("b").Command(svc.Get)
	app.CLI("c").Command(funcNameGeneric[int])
	app.CLI("d").Command(emptyCommand)
	app.CLI("e").Command(func(context.Context, NoInput) (NoOutput, NoErrors) { return NoOutput{}, nil })
	app.CLI("f").Stream(funcNameStream)
	app.HTTP("GET /g").Handler(funcNameHandler{})
	app.HTTP("GET /h").Handler(http.HandlerFunc(funcNameRaw))
	built, err := app.BuiltApp(channel.Key{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		pkg + "funcNameService.Create",
		pkg + "funcNameService.Get",
		pkg + "funcNameGeneric",
		pkg + "emptyCommand",
		"",
		pkg + "funcNameStream",
		pkg + "funcNameHandler",
		pkg + "funcNameRaw",
	}
	if len(built.Commands) != len(want) {
		t.Fatalf("got %d commands, want %d", len(built.Commands), len(want))
	}
	for i, info := range built.Commands {
		if info.Func != want[i] {
			t.Errorf("command %d: Func = %q, want %q", i, info.Func, want[i])
		}
	}
}

func TestIsLiteralPart(t *testing.T) {
	for part, want := range map[string]bool{"func1": true, "func12": true, "gowrap3": true, "func": false, "funcs": false, "Create": false, "function2x": false} {
		if got := isLiteralPart(part); got != want {
			t.Errorf("isLiteralPart(%q) = %v, want %v", part, got, want)
		}
	}
}

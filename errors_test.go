package gowuwu

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gowuwu/gowuwu/internal/channel"
)

type testUnauthorized struct {
	Unauthenticated[testUnauthorized]
}

type rateLimited struct {
	Limited[rateLimited] `http:"status=429" code:"slow_down" message:"try later"`
	Seconds              int           `http:"header=Retry-After"`
	Wait                 time.Duration `json:"wait"`
}

type missingArg struct{ Invalid[missingArg] }
type blockedCmd struct{ Forbidden[blockedCmd] }
type missingItem struct{ NotFound[missingItem] }
type duplicateItem struct{ Conflict[duplicateItem] }
type brokenBackend struct{ Unavailable[brokenBackend] }
type slowBackend struct{ Timeout[slowBackend] }

func wrapTestFailure(err error) error { return fmt.Errorf("private text: %w", err) }

func TestExitCode(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{nil, 0}, {errors.New("other"), 1}, {Internal, 1},
		{missingArg{}, 2}, {testUnauthorized{}, 3}, {blockedCmd{}, 4},
		{missingItem{}, 5}, {duplicateItem{}, 6}, {rateLimited{}, 7},
		{brokenBackend{}, 8}, {slowBackend{}, 9}, {(*missingItem)(nil), 1},
		{wrapTestFailure(&missingItem{}), 5},
		{fmt.Errorf("outer: %w", ValidationErrors(FieldError{"id", "is required"})), 2},
	} {
		if got := ExitCode(tc.err); got != tc.want {
			t.Errorf("ExitCode(%T) = %d, want %d", tc.err, got, tc.want)
		}
	}
}

func TestValidationErrors(t *testing.T) {
	if ValidationErrors() != nil {
		t.Fatal("empty validation failure")
	}
	field := FieldError{"id", "is required"}
	if field.Error() != "id: is required" {
		t.Fatal(field)
	}
	err := ValidationErrors(field)
	if e, ok := errors.AsType[*Error](err); !ok || !e.builtin || e.Code != "invalid_input" || e.Category != CategoryInvalid {
		t.Fatalf("unexpected validation error: %#v", err)
	}
}

func TestPublicFailurePayload(t *testing.T) {
	app := New(App{}, &testChannel{name: "http"})
	app.HTTP("GET /").Command(func(context.Context, NoInput) (NoOutput, Err[rateLimited]) {
		return NoOutput{}, wrapTestFailure(&rateLimited{Seconds: 2, Wait: 2 * time.Second})
	})
	app.OnBuild(func(info *Info) error {
		view, _ := info.For("http")
		view.Errors[0].Code = "changed"
		view.Errors[0] = nil
		return nil
	})
	requireBuild(t, app)
	_, err := app.Commands()[0].Run(channel.Key{}, context.Background(), "http", channel.Request{})
	e, ok := errors.AsType[*Error](err)
	if !ok || e.Code != "slow_down" || e.Message != "try later" || e.Category != CategoryLimited || e.Tag.Get("http") != "status=429" {
		t.Fatalf("public failure = %#v", err)
	}
	if fields := e.Headers(); len(fields) != 1 || fields[0].Name != "Retry-After" || e.Value(fields[0]).Int() != 2 {
		t.Fatalf("headers = %#v", fields)
	}
	var out bytes.Buffer
	enc := jsontext.NewEncoder(&out)
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		t.Fatal(err)
	}
	if err := e.WriteBody(enc); err != nil {
		t.Fatal(err)
	}
	if err := enc.WriteToken(jsontext.EndObject); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "{\"wait\":\"2s\"}\n" {
		t.Fatalf("body = %q", got)
	}
}

func TestPublicInternalErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"typed nil", (*missingItem)(nil)},
		{"undeclared", blockedCmd{}},
		{"ordinary", errors.New("private")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := New(App{}, &testChannel{name: "cli"})
			cmd := app.CLI("fail").Command(func(context.Context, NoInput) (NoOutput, Err[missingItem]) {
				return NoOutput{}, tc.err
			})
			requireBuild(t, app)
			if _, err := cmd.Call(context.Background(), NoInput{}); err != tc.err {
				t.Fatalf("Call lost the original %T", tc.err)
			}
			if _, err := app.Commands()[0].Run(channel.Key{}, context.Background(), "cli", channel.Request{}); err != Internal {
				t.Fatalf("transport error = %v, want Internal", err)
			}
		})
	}
}

type firstCode struct {
	Invalid[firstCode] `code:"duplicate"`
}
type secondCode struct {
	Invalid[secondCode] `code:"duplicate"`
}
type reservedField struct {
	Invalid[reservedField]
	Detail string `json:"detail"`
}
type wrongCategory struct{ Invalid[missingArg] }
type pointerCategory struct{ *Invalid[pointerCategory] }

func TestErrorDeclarations(t *testing.T) {
	app := New(App{}, &testChannel{name: "http"})
	app.HTTP("GET /codes").Command(func(context.Context, NoInput) (NoOutput, Err2[firstCode, secondCode]) {
		return NoOutput{}, nil
	})
	app.HTTP("GET /reserved").Command(func(context.Context, NoInput) (NoOutput, Err[reservedField]) {
		return NoOutput{}, nil
	})
	app.Command(func(context.Context, NoInput) (NoOutput, Err2[wrongCategory, pointerCategory]) {
		return NoOutput{}, nil
	})
	err := app.Build()
	for _, want := range []string{"same code", "reserved field", "embeds an error made for", "embed exactly one"} {
		requireError(t, err, want)
	}
}

type (
	resInvalidInput struct {
		Invalid[resInvalidInput] `code:"invalid_input"`
	}
	resInternal struct {
		Invalid[resInternal] `code:"internal"`
	}
	resInvalidArgs struct {
		Invalid[resInvalidArgs] `code:"invalid_args"`
	}
	resUnknownCommand struct {
		Invalid[resUnknownCommand] `code:"unknown_command"`
	}
	resInvalidBody struct {
		Invalid[resInvalidBody] `code:"invalid_body"`
	}
	resBodyTooLarge struct {
		Invalid[resBodyTooLarge] `code:"body_too_large"`
	}
	resUnsupportedBody struct {
		Invalid[resUnsupportedBody] `code:"unsupported_body"`
	}
)

func assertReservedCodeRejected[F Failure](t *testing.T, code string) {
	t.Helper()
	app := New(App{}, &testChannel{name: "http"})
	app.HTTP("GET /test").Command(func(context.Context, NoInput) (NoOutput, Err[F]) {
		return NoOutput{}, nil
	})
	err := app.Build()
	requireError(t, err, fmt.Sprintf("uses reserved built-in error code %q", code))
}

func TestReservedErrorCodesRejected(t *testing.T) {
	assertReservedCodeRejected[resInvalidInput](t, "invalid_input")
	assertReservedCodeRejected[resInternal](t, "internal")
	assertReservedCodeRejected[resInvalidArgs](t, "invalid_args")
	assertReservedCodeRejected[resUnknownCommand](t, "unknown_command")
	assertReservedCodeRejected[resInvalidBody](t, "invalid_body")
	assertReservedCodeRejected[resBodyTooLarge](t, "body_too_large")
	assertReservedCodeRejected[resUnsupportedBody](t, "unsupported_body")
}

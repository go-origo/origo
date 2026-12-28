package core

import (
	"context"
	"slices"
	"testing"

	"github.com/go-origo/origo/internal/channel"
)

func TestResponseHeaderHelpers(t *testing.T) {
	type headerInput struct {
		Dep string `ext:"hdr"`
	}
	app := New(App{}, &testChannel{name: "http"}, &testChannel{name: "cli"}, &testChannel{name: "mcp"})
	app.Resolver("hdr", func(ctx context.Context, _ NoInput) (string, NoErrors) {
		SetResponseHeader(ctx, "X-Resolver", "from-resolver")
		return "ok", nil
	})
	cmd := app.WithHTTP(func(ctx context.Context, _ NoInput, next Next) NoErrors {
		SetResponseHeader(ctx, "X-Mode", "first")
		SetResponseHeader(ctx, "X-Mode", "second")
		AddResponseHeader(ctx, "X-List", "a")
		return next(ctx)
	}).HTTP("GET /hdr").CLI("hdr").MCP("hdr").Command(func(ctx context.Context, _ headerInput) (NoOutput, NoErrors) {
		AddResponseHeader(ctx, "X-List", "b")
		SetResponseHeader(ctx, "X-Empty", "")
		SetResponseHeader(ctx, "X-Spaces", "max-age=60, public\t; ok")

		// Invalid names and values must be silently ignored.
		var nilCtx context.Context
		SetResponseHeader(nilCtx, "X-Nil", "1") //nolint:contextcheck // intentionally tests nil context handling
		AddResponseHeader(nilCtx, "X-Nil", "1") //nolint:contextcheck // intentionally tests nil context handling
		for _, badName := range []string{"", " ", "\t", "X Bad", " X-Pad", "X-Pad ", "X\tTab", "X\rCR", "X\nLF", "X:Colon", "X\x00Null"} {
			SetResponseHeader(ctx, badName, "ok")
			AddResponseHeader(ctx, badName, "ok")
		}
		for _, badValue := range []string{"a\rb", "a\nb", "a\r\nb", "a\x00b", "a\vb", "a\fb", "a\x7fb", "a\u0085b", "a\u2028b", "a\u2029b"} {
			SetResponseHeader(ctx, "X-Bad-Val", badValue)
			AddResponseHeader(ctx, "X-Bad-Val", badValue)
		}
		return NoOutput{}, nil
	})
	requireBuild(t, app)

	type recorded struct {
		name, value string
		add         bool
	}
	var got []recorded
	_, err := cmd.Info().Run(channel.Key{}, context.Background(), "http", channel.Request{
		ResponseHeader: func(name, value string, add bool) {
			got = append(got, recorded{name, value, add})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []recorded{
		{"X-Mode", "first", false},
		{"X-Mode", "second", false},
		{"X-List", "a", true},
		{"X-Resolver", "from-resolver", false},
		{"X-List", "b", true},
		{"X-Empty", "", false},
		{"X-Spaces", "max-age=60, public\t; ok", false},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("recorded headers = %+v, want %+v", got, want)
	}

	// Absent sink (CLI, MCP, Command.Call) must be safe no-ops.
	if _, err := cmd.Info().Run(channel.Key{}, context.Background(), "cli", channel.Request{}); err != nil {
		t.Fatalf("CLI Run = %v", err)
	}
	if _, err := cmd.Info().Run(channel.Key{}, context.Background(), "mcp", channel.Request{}); err != nil {
		t.Fatalf("MCP Run = %v", err)
	}
	if _, err := cmd.Call(context.Background(), headerInput{}); err != nil {
		t.Fatalf("Call = %v", err)
	}
}

func TestWithoutResponseHeaders(t *testing.T) {
	app := New(App{}, &testChannel{name: "http"})
	cmd := app.HTTP("GET /quiet").Command(func(ctx context.Context, _ NoInput) (NoOutput, NoErrors) {
		SetResponseHeader(ctx, "X-Before", "1")
		quiet := WithoutResponseHeaders(channel.Key{}, ctx)
		SetResponseHeader(quiet, "X-Quiet", "1")
		AddResponseHeader(quiet, "X-Quiet", "2")
		if Current(quiet) != Current(ctx) || ClientAddr(quiet) != ClientAddr(ctx) || !ClientAddr(quiet).IsValid() {
			t.Error("the ctx is not of the same invocation")
		}
		SetResponseHeader(ctx, "X-After", "1")
		return NoOutput{}, nil
	})
	requireBuild(t, app)
	var got []string
	_, err := cmd.Info().Run(channel.Key{}, context.Background(), "http", channel.Request{
		RemoteAddr:     "192.0.2.1:1234",
		ResponseHeader: func(name, _ string, _ bool) { got = append(got, name) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"X-Before", "X-After"}; !slices.Equal(got, want) {
		t.Errorf("headers = %q, want %q", got, want)
	}
	if ctx := t.Context(); WithoutResponseHeaders(channel.Key{}, ctx) != ctx {
		t.Error("a ctx of no invocation changed")
	}
}

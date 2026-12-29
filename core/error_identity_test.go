package core

import (
	"context"
	"errors"
	"testing"

	"github.com/go-origo/origo/internal/channel"
)

type identityFailure struct {
	NotFound[identityFailure]
	Key string `json:"key"`
}

func TestErrorIdentity(t *testing.T) {
	type token struct{}
	type secured struct {
		Token token `ext:"token"`
	}
	value := identityFailure{Key: "value"}
	wrapped := wrapTestFailure(&identityFailure{Key: "pointer"})
	sentinel := errors.New("untyped")

	for _, name := range []string{"command", "redirect", "callJSON", "resolver", "with", "http", "cli", "mcp", "cron", "ws", "grpc", "queue"} {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"nil", nil}, {"value", value}, {"wrapped", wrapped}, {"sentinel", sentinel},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				app := New(App{}, &testChannel{name: "http"}, &testChannel{name: "cli"}, &testChannel{name: "mcp"},
					&testChannel{name: "cron"}, &testChannel{name: "ws"}, &testChannel{name: "grpc"}, &testChannel{name: "queue"})
				mw := func(ctx context.Context, _ NoInput, next Next) Err[identityFailure] {
					if tc.err != nil {
						return tc.err
					}
					return next(ctx)
				}
				var got error
				switch name {
				case "command":
					cmd := app.Command(func(context.Context, NoInput) (NoOutput, Err[identityFailure]) { return NoOutput{}, tc.err })
					requireBuild(t, app)
					_, got = cmd.Call(ctx, NoInput{})
				case "redirect":
					cmd := app.Command(func(context.Context, NoInput) (Redirect, Err[identityFailure]) {
						return Redirect{URL: "https://example.com"}, tc.err
					})
					requireBuild(t, app)
					_, got = cmd.Call(ctx, NoInput{})
				case "callJSON":
					cmd := app.Command(func(context.Context, NoInput) (NoOutput, Err[identityFailure]) { return NoOutput{}, tc.err })
					requireBuild(t, app)
					_, got = cmd.Info().CallJSON(channel.Key{}, ctx, nil, nil, nil)
				case "resolver":
					app.Resolver("token", func(context.Context, NoInput) (token, Err[identityFailure]) { return token{}, tc.err })
					cmd := app.Command(func(context.Context, secured) (NoOutput, NoErrors) { return NoOutput{}, nil })
					requireBuild(t, app)
					_, got = cmd.Call(ctx, secured{})
				case "with":
					cmd := app.With(mw).Command(emptyCommand)
					requireBuild(t, app)
					_, got = cmd.Call(ctx, NoInput{})
				default:
					// Observe the raw result in an outer middleware before Run translates it.
					chain := app.With(func(ctx context.Context, _ NoInput, next Next) NoErrors {
						got = next(ctx)
						return got
					})
					switch name {
					case "http":
						chain = chain.WithHTTP(mw).HTTP("GET /")
					case "cli":
						chain = chain.WithCLI(mw).CLI("call")
					case "mcp":
						chain = chain.WithMCP(mw).MCP("call")
					case "cron":
						chain = chain.WithCRON(mw).CRON("@every 1m")
					case "ws":
						chain = chain.WithWS(mw).WS("call")
					case "queue":
						chain = chain.WithChannel(channel.Key{}, "queue", mw).Connect(channel.Key{}, "queue", "test.call")
					case "grpc":
						chain = chain.WithChannel(channel.Key{}, "grpc", mw).Connect(channel.Key{}, "grpc", "test.Calls/Call")
					}
					chain.Command(emptyCommand)
					requireBuild(t, app)
					_, public := app.Commands()[0].Run(channel.Key{}, ctx, name, channel.Request{})
					if tc.err == value || tc.err == wrapped {
						e, ok := errors.AsType[*Error](public)
						if !ok || e.Code != "identity_failure" {
							t.Fatalf("unexpected translated error %#v", public)
						}
					}
				}
				if got != tc.err || !errors.Is(got, tc.err) {
					t.Fatalf("got %T(%v), want original %T(%v)", got, got, tc.err, tc.err)
				}
				switch tc.err {
				case value:
					if decoded, ok := errors.AsType[identityFailure](got); !ok || decoded != value {
						t.Fatalf("value identity lost, got %#v", got)
					}
					if _, ok := got.(identityFailure); !ok {
						t.Fatalf("value type assertion failed for %T", got)
					}
				case wrapped:
					if decoded, ok := errors.AsType[*identityFailure](got); !ok || decoded.Key != "pointer" {
						t.Fatalf("pointer identity lost, got %#v", got)
					}
				}
			})
		}
	}
}

func TestErrorIdentitySpecialized(t *testing.T) {
	type payload struct {
		Name string `json:"name"`
	}
	type iface interface{ isIface() }
	type withIface struct {
		Val iface `ext:"iface"`
	}
	type withStruct struct {
		Val payload `ext:"val"`
	}
	value := identityFailure{Key: "value"}
	wrapped := wrapTestFailure(&identityFailure{Key: "pointer"})
	sentinel := errors.New("untyped")

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"value", value}, {"wrapped", wrapped}, {"sentinel", sentinel},
	} {
		t.Run("non_noinput_command/"+tc.name, func(t *testing.T) {
			app := New(App{})
			cmd := app.Command(func(context.Context, payload) (NoOutput, Err[identityFailure]) { return NoOutput{}, tc.err })
			requireBuild(t, app)
			_, got := cmd.Call(t.Context(), payload{Name: "x"})
			if got != tc.err || !errors.Is(got, tc.err) {
				t.Fatalf("got %T(%v), want %T(%v)", got, got, tc.err, tc.err)
			}
		})
		t.Run("non_noinput_middleware/"+tc.name, func(t *testing.T) {
			app := New(App{})
			cmd := app.With(func(context.Context, payload, Next) Err[identityFailure] { return tc.err }).
				Command(func(context.Context, payload) (NoOutput, NoErrors) { return NoOutput{}, nil })
			requireBuild(t, app)
			_, got := cmd.Call(t.Context(), payload{Name: "x"})
			if got != tc.err || !errors.Is(got, tc.err) {
				t.Fatalf("got %T(%v), want %T(%v)", got, got, tc.err, tc.err)
			}
		})
		t.Run("non_noinput_resolver/"+tc.name, func(t *testing.T) {
			app := New(App{})
			app.Resolver("val", func(context.Context, payload) (payload, Err[identityFailure]) { return payload{}, tc.err })
			cmd := app.Command(func(context.Context, withStruct) (NoOutput, NoErrors) { return NoOutput{}, nil })
			requireBuild(t, app)
			_, got := cmd.Call(WithInput(t.Context(), payload{Name: "x"}), withStruct{})
			if got != tc.err || !errors.Is(got, tc.err) {
				t.Fatalf("got %T(%v), want %T(%v)", got, got, tc.err, tc.err)
			}
		})
		t.Run("iface_noinput_resolver/"+tc.name, func(t *testing.T) {
			app := New(App{})
			app.Resolver("iface", func(context.Context, NoInput) (iface, Err[identityFailure]) { return nil, tc.err })
			cmd := app.Command(func(context.Context, withIface) (NoOutput, NoErrors) { return NoOutput{}, nil })
			requireBuild(t, app)
			_, got := cmd.Call(t.Context(), withIface{})
			if got != tc.err || !errors.Is(got, tc.err) {
				t.Fatalf("got %T(%v), want %T(%v)", got, got, tc.err, tc.err)
			}
		})
		t.Run("iface_input_resolver/"+tc.name, func(t *testing.T) {
			app := New(App{})
			app.Resolver("iface", func(context.Context, payload) (iface, Err[identityFailure]) { return nil, tc.err })
			cmd := app.Command(func(context.Context, withIface) (NoOutput, NoErrors) { return NoOutput{}, nil })
			requireBuild(t, app)
			_, got := cmd.Call(WithInput(t.Context(), payload{Name: "x"}), withIface{})
			if got != tc.err || !errors.Is(got, tc.err) {
				t.Fatalf("got %T(%v), want %T(%v)", got, got, tc.err, tc.err)
			}
		})
		t.Run("scalar_string_noinput_resolver/"+tc.name, func(t *testing.T) {
			type withStr struct {
				Val string `ext:"str"`
			}
			app := New(App{})
			app.Resolver("str", func(context.Context, NoInput) (string, Err[identityFailure]) { return "", tc.err })
			cmd := app.Command(func(context.Context, withStr) (NoOutput, NoErrors) { return NoOutput{}, nil })
			requireBuild(t, app)
			_, got := cmd.Call(t.Context(), withStr{})
			if got != tc.err || !errors.Is(got, tc.err) {
				t.Fatalf("got %T(%v), want %T(%v)", got, got, tc.err, tc.err)
			}
		})
		t.Run("scalar_int_input_resolver/"+tc.name, func(t *testing.T) {
			type withInt struct {
				Val int `ext:"num"`
			}
			app := New(App{})
			app.Resolver("num", func(context.Context, payload) (int, Err[identityFailure]) { return 0, tc.err })
			cmd := app.Command(func(context.Context, withInt) (NoOutput, NoErrors) { return NoOutput{}, nil })
			requireBuild(t, app)
			_, got := cmd.Call(WithInput(t.Context(), payload{Name: "x"}), withInt{})
			if got != tc.err || !errors.Is(got, tc.err) {
				t.Fatalf("got %T(%v), want %T(%v)", got, got, tc.err, tc.err)
			}
		})
		t.Run("before_noinput/"+tc.name, func(t *testing.T) {
			app := New(App{})
			cmd := app.Before(func(ctx context.Context, _ NoInput) (context.Context, Err[identityFailure]) { return ctx, tc.err }).
				Command(emptyCommand)
			requireBuild(t, app)
			_, got := cmd.Call(t.Context(), NoInput{})
			if got != tc.err || !errors.Is(got, tc.err) {
				t.Fatalf("got %T(%v), want %T(%v)", got, got, tc.err, tc.err)
			}
		})
		t.Run("before_input/"+tc.name, func(t *testing.T) {
			app := New(App{})
			cmd := app.Before(func(ctx context.Context, _ payload) (context.Context, Err[identityFailure]) { return ctx, tc.err }).
				Command(func(context.Context, payload) (NoOutput, NoErrors) { return NoOutput{}, nil })
			requireBuild(t, app)
			_, got := cmd.Call(t.Context(), payload{Name: "x"})
			if got != tc.err || !errors.Is(got, tc.err) {
				t.Fatalf("got %T(%v), want %T(%v)", got, got, tc.err, tc.err)
			}
		})
	}
}

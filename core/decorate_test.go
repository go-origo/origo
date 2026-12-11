package core

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-origo/origo/internal/channel"
)

type DecorateExt[S any] struct{ Ext[S] }

type decorateApp struct {
	Core[decorateApp]
	DecorateExt[decorateApp]
}

type decorateConfig struct {
	Env string
}

type decorateGreeting interface {
	Greet() string
}

type staticGreeting string

func (g staticGreeting) Greet() string { return string(g) }

func TestDecorate(t *testing.T) {
	type in struct {
		Cfg   decorateConfig   `ext:"cfg"`
		Greet decorateGreeting `ext:"greet"`
		Num   int              `ext:"shared"`
		Str   string           `ext:"shared"`
	}
	type mwIn struct {
		Cfg decorateConfig `ext:"cfg"`
	}
	type mwKey struct{}

	app := New(channel.Key{}, decorateApp{}, &testChannel{name: "http"}, &testChannel{name: "cron"})
	app.Decorate("cfg", decorateConfig{Env: "prod"})
	app.DecorateExt.Decorate("greet", decorateGreeting(staticGreeting("hello")))
	app.Decorate("shared", 42)
	app.Decorate("shared", "forty-two")

	cmd := app.With(func(ctx context.Context, m mwIn, next Next) NoErrors {
		return next(context.WithValue(ctx, mwKey{}, m.Cfg.Env))
	}).HTTP("GET /info").Cron("@every 1m").
		Doc(Doc{Summary: "Info", OperationID: "getInfo"}).
		Command(func(ctx context.Context, input in) (string, NoErrors) {
			env, _ := ctx.Value(mwKey{}).(string)
			return env + ":" + input.Greet.Greet() + ":" + input.Str, nil
		})
	requireBuild(t, app)

	if got := cmd.Info().Doc.OperationID; got != "getInfo" {
		t.Fatalf("OperationID = %q, want getInfo", got)
	}
	got, err := cmd.Call(context.Background(), in{Cfg: decorateConfig{Env: "forged"}})
	if err != nil || got != "prod:hello:forty-two" {
		t.Fatalf("Call = %q, %v", got, err)
	}
	cronOut, err := cmd.Info().Run(channel.Key{}, context.Background(), "cron", channel.Request{})
	if err != nil || cronOut != "prod:hello:forty-two" {
		t.Fatalf("Run(cron) = %v, %v", cronOut, err)
	}
}

func TestDecorateValidation(t *testing.T) {
	type payload struct {
		Cfg decorateConfig `json:"cfg"`
	}
	app := New(channel.Key{}, App{})
	app.Decorate("", decorateConfig{})
	app.Decorate("cfg", decorateConfig{Env: "a"})
	app.Decorate("cfg", decorateConfig{Env: "b"})
	app.Command(func(context.Context, payload) (NoOutput, NoErrors) { return NoOutput{}, nil })
	err := app.Build()
	for _, want := range []string{"decorate_test.go:", "needs a name", "only one can give", "only a resolver can give it"} {
		requireError(t, err, want)
	}
}

func TestCronAndWithCron(t *testing.T) {
	type cronTag struct {
		Schedule string `cron:"expr"`
	}
	type cronCountKey struct{}

	app := New(channel.Key{}, App{}, &testChannel{name: "http"}, &testChannel{name: "cron"})
	app.WithCron(func(ctx context.Context, _ NoInput, next Next) NoErrors {
		return next(context.WithValue(ctx, cronCountKey{}, "cron-mw"))
	}).HTTP("GET /run").Cron("@hourly").Command(func(ctx context.Context, _ NoInput) (string, NoErrors) {
		v, _ := ctx.Value(cronCountKey{}).(string)
		return Current(ctx).Channel + ":" + v, nil
	})
	// Multiple jobs are allowed on the exact same schedule.
	app.Cron("@hourly").Command(emptyCommand)
	requireBuild(t, app)

	cmds := app.Commands()
	if got := cmds[0].Address("cron"); got != "@hourly" {
		t.Fatalf("Address(cron) = %q, want @hourly", got)
	}
	if got := cmds[0].String(); got != "GET /run" {
		t.Fatalf("String() = %q", got)
	}
	if got := cmds[1].String(); got != "@hourly" {
		t.Fatalf("cron-only String() = %q, want @hourly", got)
	}

	out, err := cmds[0].Run(channel.Key{}, context.Background(), "cron", channel.Request{})
	if err != nil || out != "cron:cron-mw" {
		t.Fatalf("Run(cron) = %v, %v", out, err)
	}
	out, err = cmds[0].Run(channel.Key{}, context.Background(), "http", channel.Request{})
	if err != nil || out != "http:" {
		t.Fatalf("Run(http) = %v, %v", out, err)
	}

	bad := New(channel.Key{}, App{}, &testChannel{name: "http"})
	bad.Cron("@hourly").Branch()
	bad.Doc(Doc{OperationID: "opOnly"}).Branch().HTTP("GET /op").Command(emptyCommand)
	bad.Cron("  @hourly").Command(emptyCommand)
	bad.Cron("").Command(emptyCommand)
	bad.WithCron(passThrough).HTTP("GET /no-cron").Command(emptyCommand)
	bad.WithCron((func(context.Context, NoInput, Next) NoErrors)(nil)).Command(emptyCommand)
	bad.Command(func(context.Context, cronTag) (NoOutput, NoErrors) { return NoOutput{}, nil })
	err = bad.Build()
	for _, want := range []string{
		"CRON cannot be used as a Branch prefix",
		"Doc is only for a command",
		`CRON("  @hourly") isn't an address`,
		`CRON("") isn't an address`,
		"doesn't have the channel CRON",
		"middleware is nil",
		`cron has no "expr"`,
	} {
		requireError(t, err, want)
	}

	noCronCmds := New(channel.Key{}, App{}, &testChannel{name: "http"}, &testChannel{name: "cron"})
	noCronCmds.WithCron(passThrough).HTTP("GET /only-http").Command(emptyCommand)
	requireError(t, noCronCmds.Build(), "WithCRON has no CRON commands")
}

type confirmTag string

type valueConfirmInput struct {
	Target string     `json:"target" validate:"required"`
	Tag    confirmTag `ext:"tag"`
}

func (in *valueConfirmInput) InTransform(context.Context) error {
	in.Target = strings.TrimSpace(in.Target)
	return nil
}

func (in valueConfirmInput) CLIConfirm(context.Context) string {
	return "delete " + in.Target + " (" + string(in.Tag) + ")?"
}

type ptrConfirmInput struct {
	ID int `json:"id"`
}

func (in *ptrConfirmInput) CLIConfirm(context.Context) string {
	return "confirm pointer"
}

func TestCLIConfirmHook(t *testing.T) {
	app := New(channel.Key{}, App{}, &testChannel{name: "cli"}, &testChannel{name: "http"})
	app.Decorate("tag", confirmTag("prod"))

	var ran bool
	cmdVal := app.CLI("rm").HTTP("DELETE /rm").Command(func(_ context.Context, in valueConfirmInput) (string, NoErrors) {
		ran = true
		return in.Target, nil
	})
	cmdPtr := app.CLI("ptr").Command(func(_ context.Context, in ptrConfirmInput) (int, NoErrors) {
		return in.ID, nil
	})
	cmdPlain := app.CLI("plain").Command(emptyCommand)
	requireBuild(t, app)

	var seenPrompt string
	out, err := cmdVal.Info().Run(channel.Key{}, context.Background(), "cli", channel.Request{
		Read: func(field string) (channel.Raw, bool, error) {
			if field == "target" {
				return channel.Raw{Text: []string{"  db  "}}, true, nil
			}
			return channel.Raw{}, false, nil
		},
		Confirm: func(prompt string) error {
			seenPrompt = prompt
			return nil
		},
	})
	if err != nil || out != "db" || !ran || seenPrompt != "delete db (prod)?" {
		t.Fatalf("confirmed Run = %v, %v, ran=%v, prompt=%q", out, err, ran, seenPrompt)
	}

	ran = false
	_, err = cmdVal.Info().Run(channel.Key{}, context.Background(), "cli", channel.Request{
		Read: func(field string) (channel.Raw, bool, error) {
			if field == "target" {
				return channel.Raw{Text: []string{"db"}}, true, nil
			}
			return channel.Raw{}, false, nil
		},
		Confirm: func(string) error {
			return ChannelError(channel.Key{}, CategoryInvalid, "aborted", "confirmation declined")
		},
	})
	if ran {
		t.Fatal("command executed after confirmation failure")
	}
	if pub, ok := errors.AsType[*Error](err); !ok || pub.Code != "aborted" {
		t.Fatalf("declined error = %#v, want aborted", err)
	}

	// Validation runs before confirmation.
	confirmCalled := false
	_, err = cmdVal.Info().Run(channel.Key{}, context.Background(), "cli", channel.Request{
		Confirm: func(string) error {
			confirmCalled = true
			return nil
		},
	})
	if confirmCalled || err == nil {
		t.Fatalf("confirmCalled=%v, err=%v, want validation error before confirm", confirmCalled, err)
	}

	// Pointer receiver CLIConfirm and plain NoInput without CLIConfirm.
	seenPrompt = ""
	out, err = cmdPtr.Info().Run(channel.Key{}, context.Background(), "cli", channel.Request{
		Read: func(string) (channel.Raw, bool, error) { return channel.Raw{Text: []string{"9"}}, true, nil },
		Confirm: func(prompt string) error {
			seenPrompt = prompt
			return nil
		},
	})
	if err != nil || out != 9 || seenPrompt != "confirm pointer" {
		t.Fatalf("pointer CLIConfirm = %v, %v, prompt=%q", out, err, seenPrompt)
	}

	seenPrompt = "unset"
	if _, err := cmdPlain.Info().Run(channel.Key{}, context.Background(), "cli", channel.Request{
		Confirm: func(prompt string) error {
			seenPrompt = prompt
			return nil
		},
	}); err != nil || seenPrompt != "" {
		t.Fatalf("plain confirm = %v, prompt=%q", err, seenPrompt)
	}

	// Command.Call and HTTP never trigger confirmation.
	if _, err := cmdVal.Call(context.Background(), valueConfirmInput{Target: "ok"}); err != nil {
		t.Fatalf("Call = %v", err)
	}
	if _, err := cmdVal.Info().Run(channel.Key{}, context.Background(), "http", channel.Request{
		Read: func(string) (channel.Raw, bool, error) { return channel.Raw{Text: []string{"ok"}}, true, nil },
	}); err != nil {
		t.Fatalf("HTTP Run = %v", err)
	}
}

func TestErrorIdentityWithCronAndDecorate(t *testing.T) {
	value := identityFailure{Key: "value"}
	wrapped := wrapTestFailure(&identityFailure{Key: "pointer"})
	sentinel := errors.New("untyped")

	type dep struct{ Error error }
	type depInput struct {
		Dep dep `ext:"dep"`
	}

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"nil", nil}, {"value", value}, {"wrapped", wrapped}, {"sentinel", sentinel},
	} {
		t.Run("cron/"+tc.name, func(t *testing.T) {
			app := New(channel.Key{}, App{}, &testChannel{name: "cron"})
			app.Decorate("dep", dep{Error: tc.err})
			var got error
			app.With(func(ctx context.Context, _ NoInput, next Next) NoErrors {
				got = next(ctx)
				return got
			}).WithCron(func(ctx context.Context, in depInput, next Next) Err[identityFailure] {
				if in.Dep.Error != nil {
					return in.Dep.Error
				}
				return next(ctx)
			}).Cron("@every 1m").Command(emptyCommand)
			requireBuild(t, app)
			_, public := app.Commands()[0].Run(channel.Key{}, context.Background(), "cron", channel.Request{})
			if tc.err == value || tc.err == wrapped {
				e, ok := errors.AsType[*Error](public)
				if !ok || e.Code != "identity_failure" {
					t.Fatalf("unexpected translated error %#v", public)
				}
			}
			if got != tc.err || !errors.Is(got, tc.err) {
				t.Fatalf("got %T(%v), want %T(%v)", got, got, tc.err, tc.err)
			}
		})
	}
}

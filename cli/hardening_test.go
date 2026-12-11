package cli_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

func TestHelpOfHelp(t *testing.T) {
	want, err := exec(t, "help")
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"help", "--help"}, {"help", "-h"}, {"help", "-help"}} {
		if out, err := exec(t, args...); err != nil || out != want {
			t.Errorf("%q: out = %q, err = %v; want the app help", args, out, err)
		}
	}
	single, _ := exec(t, "todo", "create", "--help")
	if out, err := exec(t, "help", "todo", "create", "--help"); err != nil || out != single {
		t.Errorf("help todo create --help: out = %q, err = %v", out, err)
	}
}

func TestUnknownFlagSuggestion(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"todo", "create", "Milk", "--titel", "x"}, "unknown flag --titel (did you mean --title?)"},
		{[]string{"todo", "create", "Milk", "--DryRun"}, "(did you mean --dryRun?)"},
		{[]string{"todo", "create", "Milk", "--trace-di=x"}, "(did you mean --trace-id?)"},
	} {
		if _, err := exec(t, tc.args...); core.ExitCode(err) != 2 || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v, want %q", tc.args, err, tc.want)
		}
	}
	if _, err := exec(t, "todo", "create", "Milk", "--zzzzzz"); err == nil || strings.Contains(err.Error(), "did you mean") {
		t.Errorf("unrelated flag: err = %v, want no suggestion", err)
	}
}

func TestAttachReportsEveryError(t *testing.T) {
	type dup struct {
		Help string `json:"help"`
	}
	app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: &bytes.Buffer{}}))
	noop := func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil }
	app.CLI("help me").Command(noop)
	app.Set(cli.Confirm, 42).CLI("wipe").Command(noop)
	app.CLI("clash").Command(func(context.Context, dup) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
	err := app.Build()
	if err == nil {
		t.Fatal("Build() = nil")
	}
	for _, want := range []string{`"help" is reserved`, "cli.Confirm requires a string value", "the flag --help has two meanings"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Build() = %v, missing %q", err, want)
		}
	}
}

func TestUnknownCommandIsSanitized(t *testing.T) {
	for _, args := range [][]string{
		{"\x1b]0;pwned\x07nope"},
		{"--\x1b[31mred"},
		{"x\x1b[2Jy", "--flag"},
	} {
		_, err := exec(t, args...)
		if core.ExitCode(err) != 2 || !strings.HasPrefix(err.Error(), "unknown command: ") {
			t.Fatalf("%q: err = %v", args, err)
		}
		if strings.ContainsAny(err.Error(), "\x1b\x07") {
			t.Errorf("%q: err = %q keeps control bytes", args, err)
		}
	}
}

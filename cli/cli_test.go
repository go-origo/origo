package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
)

// stubChannel lets a command exist without a CLI address.
type stubChannel struct{}

func (stubChannel) Name() string                          { return "mcp" }
func (stubChannel) Attach(channel.Key, *core.Built) error { return nil }

type createIn struct {
	Title  string        `json:"title" validate:"required"`
	Tags   []string      `json:"tags"`
	DryRun bool          `json:"dryRun"`
	Wait   time.Duration `json:"wait"`
	Trace  string        `json:"trace" cli:"flag=trace-id"`
}

type createOut struct {
	Title  string        `json:"title"`
	Tags   []string      `json:"tags"`
	DryRun bool          `json:"dryRun"`
	Wait   time.Duration `json:"wait"`
	Trace  string        `json:"trace"`
}

type listIn struct {
	Filter string `json:"filter"`
}

type listOut struct {
	Cmd    string `json:"cmd"`
	Filter string `json:"filter"`
}

type (
	authFail struct {
		core.Unauthenticated[authFail]
	}
	forbiddenFail struct {
		core.Forbidden[forbiddenFail]
	}
	missingFail struct{ core.NotFound[missingFail] }
)

func newApp(t *testing.T) (*core.App, *bytes.Buffer) {
	t.Helper()
	buf := &bytes.Buffer{}
	app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: buf}))
	app.CLI("todo create").Doc(core.Doc{Summary: "Create a todo"}).
		Command(func(_ context.Context, in createIn) (createOut, core.NoErrors) {
			return createOut(in), nil
		})
	app.CLI("todo list").Doc(core.Doc{Summary: "List todos"}).
		Command(func(_ context.Context, in listIn) (listOut, core.NoErrors) {
			return listOut{"list", in.Filter}, nil
		})
	app.CLI("todo list all").Doc(core.Doc{Summary: "List every todo"}).
		Command(func(_ context.Context, in listIn) (listOut, core.NoErrors) {
			return listOut{"list all", in.Filter}, nil
		})
	app.CLI("admin ban").Doc(core.Doc{Summary: "Ban a user"}).
		Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
	app.CLI("fail auth").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[authFail]) {
		return core.NoOutput{}, authFail{}
	})
	app.CLI("fail forbidden").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[forbiddenFail]) {
		return core.NoOutput{}, forbiddenFail{}
	})
	app.CLI("fail missing").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[missingFail]) {
		return core.NoOutput{}, missingFail{}
	})
	app.CLI("fail internal").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, errors.New("boom")
	})
	return app, buf
}

func exec(t *testing.T, args ...string) (string, error) {
	t.Helper()
	app, buf := newApp(t)
	err := app.Exec(t.Context(), args...)
	return buf.String(), err
}

func create(t *testing.T, args ...string) createOut {
	t.Helper()
	out, err := exec(t, append([]string{"todo", "create"}, args...)...)
	if err != nil {
		t.Fatalf("%q: %v", args, err)
	}
	var raw struct {
		createOut
		Wait string `json:"wait"` // a Go duration string
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatalf("%q: bad output %q: %v", args, out, err)
	}
	got := raw.createOut
	got.Wait, err = time.ParseDuration(raw.Wait)
	if err != nil {
		t.Fatalf("%q: bad wait in %q: %v", args, out, err)
	}
	return got
}

func TestFlagForms(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want createOut
	}{
		{"flag value", []string{"--title", "Milk"}, createOut{Title: "Milk"}},
		{"flag=value", []string{"--title=Milk"}, createOut{Title: "Milk"}},
		{"value containing =", []string{"--title=a=b"}, createOut{Title: "a=b"}},
		{"positional", []string{"Milk"}, createOut{Title: "Milk"}},
		{"bool flag", []string{"Milk", "--dryRun"}, createOut{Title: "Milk", DryRun: true}},
		{"bool true", []string{"Milk", "--dryRun=true"}, createOut{Title: "Milk", DryRun: true}},
		{"bool false", []string{"Milk", "--dryRun=false"}, createOut{Title: "Milk"}},
		{"bool then positional", []string{"--dryRun", "Milk"}, createOut{Title: "Milk", DryRun: true}},
		{"repeated slice flags", []string{"--title", "Milk", "--tags", "a", "--tags=b"}, createOut{Title: "Milk", Tags: []string{"a", "b"}}},
		{"positional slice", []string{"Milk", "a"}, createOut{Title: "Milk", Tags: []string{"a"}}},
		{"positional skips supplied", []string{"--title", "Milk", "a"}, createOut{Title: "Milk", Tags: []string{"a"}}},
		{"duration", []string{"Milk", "--wait", "1m30s"}, createOut{Title: "Milk", Wait: 90 * time.Second}},
		{"outside flag", []string{"Milk", "--trace-id", "t1"}, createOut{Title: "Milk", Trace: "t1"}},
		{"single-dash flag value", []string{"-title", "Milk"}, createOut{Title: "Milk"}},
		{"single-dash flag=value", []string{"-title=Milk", "-dryRun", "-trace-id=t2"}, createOut{Title: "Milk", DryRun: true, Trace: "t2"}},
		{"negative positional preserved", []string{"-1"}, createOut{Title: "-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := create(t, tc.args...)
			if got.Title != tc.want.Title || got.DryRun != tc.want.DryRun || got.Wait != tc.want.Wait ||
				got.Trace != tc.want.Trace || !slices.Equal(got.Tags, tc.want.Tags) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestDurationOutput(t *testing.T) {
	out, err := exec(t, "todo", "create", "Milk", "--wait", "90s")
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatal(err)
	}
	if raw["wait"] != "1m30s" {
		t.Fatalf("wait = %v in %s", raw["wait"], out)
	}
	if !strings.Contains(out, "\n") {
		t.Fatalf("output is not indented: %q", out)
	}
}

func TestEndOfFlags(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--", "--help"}, "--help"},
		{[]string{"--", "--foo"}, "--foo"},
		{[]string{"--", "-h"}, "-h"},
		{[]string{"--title", "ignored-by", "--"}, "ignored-by"},
	} {
		got := create(t, tc.args...)
		if got.Title != tc.want {
			t.Errorf("%q: title = %q, want %q", tc.args, got.Title, tc.want)
		}
	}
	got := create(t, "--title", "Milk", "--", "--tag")
	if got.Title != "Milk" || !slices.Equal(got.Tags, []string{"--tag"}) {
		t.Errorf("got %+v", got)
	}
}

func TestLongestPrefix(t *testing.T) {
	out, err := exec(t, "todo", "list", "--filter", "x")
	if err != nil || !strings.Contains(out, `"list"`) || !strings.Contains(out, `"x"`) {
		t.Fatalf("out = %q, err = %v", out, err)
	}
	out, err = exec(t, "todo", "list", "all", "--filter", "y")
	if err != nil || !strings.Contains(out, `"list all"`) || !strings.Contains(out, `"y"`) {
		t.Fatalf("out = %q, err = %v", out, err)
	}
	out, err = exec(t, "todo", "list", "other")
	if err != nil || !strings.Contains(out, `"other"`) || !strings.Contains(out, `"list"`) {
		t.Fatalf("out = %q, err = %v", out, err)
	}
}

func TestOutsideNotPositional(t *testing.T) {
	_, err := exec(t, "todo", "create", "Milk", "a", "true", "1s", "t1")
	if core.ExitCode(err) != 2 || !strings.Contains(err.Error(), `unexpected argument "t1"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestNoOutputIsSilent(t *testing.T) {
	out, err := exec(t, "admin", "ban")
	if err != nil || out != "" {
		t.Fatalf("out = %q, err = %v", out, err)
	}
}

func TestExitCodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{"ok", []string{"todo", "create", "Milk"}, 0},
		{"no output", []string{"admin", "ban"}, 0},
		{"help", []string{"help"}, 0},
		{"unknown command", []string{"nope"}, 2},
		{"unknown flag", []string{"todo", "create", "--nope"}, 2},
		{"missing value", []string{"todo", "create", "--title"}, 2},
		{"repeated scalar", []string{"todo", "create", "--title", "a", "--title", "b"}, 2},
		{"repeated bool", []string{"todo", "create", "Milk", "--dryRun", "--dryRun"}, 2},
		{"extra positional", []string{"admin", "ban", "x"}, 2},
		{"bad value", []string{"todo", "create", "Milk", "--wait", "soon"}, 2},
		{"validation", []string{"todo", "create"}, 2},
		{"unauthenticated", []string{"fail", "auth"}, 3},
		{"forbidden", []string{"fail", "forbidden"}, 4},
		{"not found", []string{"fail", "missing"}, 5},
		{"internal", []string{"fail", "internal"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := exec(t, tc.args...)
			if got := core.ExitCode(err); got != tc.want {
				t.Fatalf("ExitCode = %d, want %d (err: %v)", got, tc.want, err)
			}
		})
	}
}

func TestArgumentErrorsArePublic(t *testing.T) {
	_, err := exec(t, "todo", "create", "--nope")
	e, ok := errors.AsType[*core.Error](err)
	if !ok || e.Category != core.CategoryInvalid || e.Code != "invalid_args" {
		t.Fatalf("err = %#v", err)
	}
	if !strings.Contains(e.Message, "unknown flag --nope") || !strings.Contains(e.Message, "usage: todo create") {
		t.Fatalf("message = %q", e.Message)
	}
}

type helpFlag struct {
	Help string `json:"help"`
}
type shortFlag struct {
	H string `json:"h"`
}
type dupFlag struct {
	Dup   string `json:"dup"`
	Other string `json:"other" cli:"flag=DUP"`
}

func TestAttachErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		reg  func(*core.App)
		want string
	}{
		{"reserved command", func(a *core.App) {
			a.CLI("help me").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, nil
			})
		}, `"help" is reserved`},
		{"reserved commands", func(a *core.App) {
			a.CLI("commands").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, nil
			})
		}, `"commands" is reserved`},
		{"help flag", func(a *core.App) {
			a.CLI("x").Command(func(context.Context, helpFlag) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
		}, "--help"},
		{"h flag", func(a *core.App) {
			a.CLI("x").Command(func(context.Context, shortFlag) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
		}, "--h "},
		{"duplicate case-insensitive", func(a *core.App) {
			a.CLI("x").Command(func(context.Context, dupFlag) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
		}, "--DUP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: &bytes.Buffer{}}))
			tc.reg(app)
			err := app.Build()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestCommandWithoutCLISkipped(t *testing.T) {
	app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: &bytes.Buffer{}}), stubChannel{})
	app.MCP("only_mcp").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
}

func TestName(t *testing.T) {
	if got := cli.New(cli.Config{}).Name(); got != "cli" {
		t.Fatalf("Name = %q", got)
	}
}

func TestMCPCommandReservedOnlyWhenMCPAttached(t *testing.T) {
	t.Run("rejected with mcp channel", func(t *testing.T) {
		app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: &bytes.Buffer{}}), mcp.New(mcp.Config{}))
		app.CLI("mcp status").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
		err := app.Build()
		if err == nil || !strings.Contains(err.Error(), `"mcp" is reserved when the MCP channel is attached`) {
			t.Fatalf("err = %v, want mcp reservation error", err)
		}
	})

	t.Run("allowed without mcp channel", func(t *testing.T) {
		buf := &bytes.Buffer{}
		app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: buf}))
		app.CLI("mcp status").Command(func(context.Context, core.NoInput) (string, core.NoErrors) {
			return "ok", nil
		})
		if err := app.Exec(t.Context(), "mcp", "status"); err != nil {
			t.Fatalf("Exec = %v", err)
		}
		if !strings.Contains(buf.String(), `"ok"`) {
			t.Fatalf("out = %q", buf.String())
		}
	})
}

func TestErrorMessagesAreSanitized(t *testing.T) {
	_, err := exec(t, "todo", "create", "--x\x1b]0;pwned\a")
	if err == nil || strings.ContainsRune(err.Error(), 0x1b) || !strings.Contains(err.Error(), "unknown flag --x") {
		t.Fatalf("unknown flag err = %q", err)
	}
	_, err = exec(t, "lis\x1b")
	if err == nil || !strings.Contains(err.Error(), "Did you mean") || strings.ContainsRune(err.Error(), 0x1b) {
		t.Fatalf("suggestion err = %q", err)
	}
}

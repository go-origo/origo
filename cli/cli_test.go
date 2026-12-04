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

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/internal/channel"
	"github.com/gowuwu/gowuwu/mcp"
)

// stubChannel lets a command exist without a CLI address.
type stubChannel struct{}

func (stubChannel) Name() string                            { return "mcp" }
func (stubChannel) Attach(channel.Key, *gowuwu.Built) error { return nil }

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
		gowuwu.Unauthenticated[authFail]
	}
	forbiddenFail struct {
		gowuwu.Forbidden[forbiddenFail]
	}
	missingFail struct{ gowuwu.NotFound[missingFail] }
)

func newApp(t *testing.T) (*gowuwu.App, *bytes.Buffer) {
	t.Helper()
	buf := &bytes.Buffer{}
	app := gowuwu.New(gowuwu.App{}, cli.New(cli.Config{Out: buf}))
	app.CLI("todo create").Doc(gowuwu.Doc{Summary: "Create a todo"}).
		Command(func(_ context.Context, in createIn) (createOut, gowuwu.NoErrors) {
			return createOut(in), nil
		})
	app.CLI("todo list").Doc(gowuwu.Doc{Summary: "List todos"}).
		Command(func(_ context.Context, in listIn) (listOut, gowuwu.NoErrors) {
			return listOut{"list", in.Filter}, nil
		})
	app.CLI("todo list all").Doc(gowuwu.Doc{Summary: "List every todo"}).
		Command(func(_ context.Context, in listIn) (listOut, gowuwu.NoErrors) {
			return listOut{"list all", in.Filter}, nil
		})
	app.CLI("admin ban").Doc(gowuwu.Doc{Summary: "Ban a user"}).
		Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.NoErrors) {
			return gowuwu.NoOutput{}, nil
		})
	app.CLI("fail auth").Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.Err[authFail]) {
		return gowuwu.NoOutput{}, authFail{}
	})
	app.CLI("fail forbidden").Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.Err[forbiddenFail]) {
		return gowuwu.NoOutput{}, forbiddenFail{}
	})
	app.CLI("fail missing").Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.Err[missingFail]) {
		return gowuwu.NoOutput{}, missingFail{}
	})
	app.CLI("fail internal").Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.NoErrors) {
		return gowuwu.NoOutput{}, errors.New("boom")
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
	// the title is supplied by the flag, so "--" values fill the next field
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
	// not a longer command: "all" is a value of "todo list"
	out, err = exec(t, "todo", "list", "other")
	if err != nil || !strings.Contains(out, `"other"`) || !strings.Contains(out, `"list"`) {
		t.Fatalf("out = %q, err = %v", out, err)
	}
}

func TestOutsideNotPositional(t *testing.T) {
	_, err := exec(t, "todo", "create", "Milk", "a", "true", "1s", "t1")
	if gowuwu.ExitCode(err) != 2 || !strings.Contains(err.Error(), `unexpected argument "t1"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestNoOutputIsSilent(t *testing.T) {
	out, err := exec(t, "admin", "ban")
	if err != nil || out != "" {
		t.Fatalf("out = %q, err = %v", out, err)
	}
}

func TestHelp(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		want    []string
		notWant []string
	}{
		{"help", []string{"help"}, []string{"todo create", "todo list", "todo list all", "admin ban", "Create a todo", "Ban a user"}, nil},
		{"help prefix", []string{"help", "todo"}, []string{"todo create", "todo list"}, []string{"admin ban", "fail auth"}},
		{"help exact", []string{"help", "todo", "create"}, []string{"todo create"}, []string{"todo list"}},
		{"prefix --help", []string{"todo", "--help"}, []string{"todo create", "todo list all"}, []string{"admin ban"}},
		{"prefix -h", []string{"todo", "-h"}, []string{"todo create"}, []string{"admin ban"}},
		{"command --help", []string{"todo", "create", "--help"}, []string{"todo create --title ...", "[--tags]", "[--trace-id]"}, []string{"todo list", "admin"}},
		{"command -h", []string{"todo", "create", "-h"}, []string{"todo create"}, []string{"todo list"}},
		{"help after value", []string{"todo", "create", "Milk", "--help"}, []string{"todo create"}, []string{"todo list"}},
		{"help after bool", []string{"todo", "create", "--dryRun", "--help"}, []string{"todo create"}, nil},
		{"longest command only", []string{"todo", "list", "--help"}, []string{"todo list"}, []string{"todo list all", "todo create"}},
		{"global --help", []string{"--help"}, []string{"todo create", "admin ban"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec(t, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tc.want {
				if !strings.Contains(out, w) {
					t.Errorf("missing %q in\n%s", w, out)
				}
			}
			for _, w := range tc.notWant {
				if strings.Contains(out, w) {
					t.Errorf("unexpected %q in\n%s", w, out)
				}
			}
		})
	}
}

func TestHelpAligned(t *testing.T) {
	out, err := exec(t, "help", "todo")
	if err != nil {
		t.Fatal(err)
	}
	col := -1
	for _, line := range strings.Split(strings.TrimSpace(out), "\n")[1:] {
		i := strings.Index(line, "Create a todo")
		if i < 0 {
			i = strings.Index(line, "List ")
		}
		if i < 0 {
			t.Fatalf("no summary in %q", line)
		}
		if col >= 0 && col != i {
			t.Fatalf("summaries not aligned:\n%s", out)
		}
		col = i
	}
}

func TestHelpIsNotTriggered(t *testing.T) {
	// --help is the value of --title
	if got := create(t, "--title", "--help"); got.Title != "--help" {
		t.Errorf("title = %q", got.Title)
	}
	if got := create(t, "--title", "-h"); got.Title != "-h" {
		t.Errorf("title = %q", got.Title)
	}
	// --help after "--" is a value
	if got := create(t, "--", "--help"); got.Title != "--help" {
		t.Errorf("title = %q", got.Title)
	}
	// --title=--help is a single token
	if got := create(t, "--title=--help"); got.Title != "--help" {
		t.Errorf("title = %q", got.Title)
	}
	// the output of help would contain "Commands:"
	out, err := exec(t, "todo", "create", "--title", "--help")
	if err != nil || strings.Contains(out, "Commands:") {
		t.Errorf("out = %q, err = %v", out, err)
	}
}

func TestUnknownCommandHelp(t *testing.T) {
	for _, args := range [][]string{
		{"nope", "--help"},
		{"help", "nope"},
		{"todo", "nope", "--help"},
		{"nope", "--", "--help"},
	} {
		out, err := exec(t, args...)
		if gowuwu.ExitCode(err) != 2 || !strings.Contains(err.Error(), "unknown command") || out != "" {
			t.Errorf("%q: out = %q, err = %v", args, out, err)
		}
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
			if got := gowuwu.ExitCode(err); got != tc.want {
				t.Fatalf("ExitCode = %d, want %d (err: %v)", got, tc.want, err)
			}
		})
	}
}

func TestArgumentErrorsArePublic(t *testing.T) {
	_, err := exec(t, "todo", "create", "--nope")
	e, ok := errors.AsType[*gowuwu.Error](err)
	if !ok || e.Category != gowuwu.CategoryInvalid || e.Code != "invalid_args" {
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
		reg  func(*gowuwu.App)
		want string
	}{
		{"reserved command", func(a *gowuwu.App) {
			a.CLI("help me").Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.NoErrors) {
				return gowuwu.NoOutput{}, nil
			})
		}, `"help" is reserved`},
		{"help flag", func(a *gowuwu.App) {
			a.CLI("x").Command(func(context.Context, helpFlag) (gowuwu.NoOutput, gowuwu.NoErrors) { return gowuwu.NoOutput{}, nil })
		}, "--help"},
		{"h flag", func(a *gowuwu.App) {
			a.CLI("x").Command(func(context.Context, shortFlag) (gowuwu.NoOutput, gowuwu.NoErrors) { return gowuwu.NoOutput{}, nil })
		}, "--h "},
		{"duplicate case-insensitive", func(a *gowuwu.App) {
			a.CLI("x").Command(func(context.Context, dupFlag) (gowuwu.NoOutput, gowuwu.NoErrors) { return gowuwu.NoOutput{}, nil })
		}, "--DUP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := gowuwu.New(gowuwu.App{}, cli.New(cli.Config{Out: &bytes.Buffer{}}))
			tc.reg(app)
			err := app.Build()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestCommandWithoutCLISkipped(t *testing.T) {
	app := gowuwu.New(gowuwu.App{}, cli.New(cli.Config{Out: &bytes.Buffer{}}), stubChannel{})
	app.MCP("only_mcp").Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.NoErrors) {
		return gowuwu.NoOutput{}, nil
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
		app := gowuwu.New(gowuwu.App{}, cli.New(cli.Config{Out: &bytes.Buffer{}}), mcp.New(mcp.Config{}))
		app.CLI("mcp status").Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.NoErrors) {
			return gowuwu.NoOutput{}, nil
		})
		err := app.Build()
		if err == nil || !strings.Contains(err.Error(), `"mcp" is reserved when the MCP channel is attached`) {
			t.Fatalf("err = %v, want mcp reservation error", err)
		}
	})

	t.Run("allowed without mcp channel", func(t *testing.T) {
		buf := &bytes.Buffer{}
		app := gowuwu.New(gowuwu.App{}, cli.New(cli.Config{Out: buf}))
		app.CLI("mcp status").Command(func(context.Context, gowuwu.NoInput) (string, gowuwu.NoErrors) {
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

func TestPositionalArgumentsPreferCommandFieldsOverMiddleware(t *testing.T) {
	type mwIn struct {
		Env    string `json:"env"`
		Second string `json:"second"`
	}
	type cmdIn struct {
		First  string `json:"first"`
		Second string `json:"second"`
		Third  string `json:"third"`
	}
	var gotEnv, gotMwSecond string
	var gotCmd cmdIn
	buf := &bytes.Buffer{}
	app := gowuwu.New(gowuwu.App{}, cli.New(cli.Config{Out: buf}))
	app.With(func(ctx context.Context, in mwIn, next gowuwu.Next) gowuwu.NoErrors {
		gotEnv, gotMwSecond = in.Env, in.Second
		err := next(ctx)
		return err
	}).CLI("run").Command(func(_ context.Context, in cmdIn) (cmdIn, gowuwu.NoErrors) {
		gotCmd = in
		return in, nil
	})
	if err := app.Exec(t.Context(), "run", "one", "two", "three"); err != nil {
		t.Fatalf("Exec positional = %v", err)
	}
	if gotCmd != (cmdIn{"one", "two", "three"}) || gotMwSecond != "two" || gotEnv != "" {
		t.Fatalf("positional got cmd=%+v mw=(%q,%q)", gotCmd, gotEnv, gotMwSecond)
	}
	if err := app.Exec(t.Context(), "run", "--env", "prod", "uno", "dos", "tres"); err != nil {
		t.Fatalf("Exec with flag = %v", err)
	}
	if gotCmd != (cmdIn{"uno", "dos", "tres"}) || gotMwSecond != "dos" || gotEnv != "prod" {
		t.Fatalf("flag+positional got cmd=%+v mw=(%q,%q)", gotCmd, gotEnv, gotMwSecond)
	}
}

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

	"github.com/origo-go/origo/cli"
	"github.com/origo-go/origo/core"
	"github.com/origo-go/origo/internal/channel"
	"github.com/origo-go/origo/mcp"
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
	app := core.New(core.App{}, cli.New(cli.Config{Out: buf}))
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
		{"global -help", []string{"-help"}, []string{"todo create", "admin ban"}, nil},
		{"command -help", []string{"todo", "create", "-help"}, []string{"todo create"}, []string{"todo list"}},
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
	if got := create(t, "--title", "--help"); got.Title != "--help" {
		t.Errorf("title = %q", got.Title)
	}
	if got := create(t, "--title", "-h"); got.Title != "-h" {
		t.Errorf("title = %q", got.Title)
	}
	if got := create(t, "--title", "-help"); got.Title != "-help" {
		t.Errorf("title = %q", got.Title)
	}
	if got := create(t, "-title", "--help"); got.Title != "--help" {
		t.Errorf("title = %q", got.Title)
	}
	if got := create(t, "--", "--help"); got.Title != "--help" {
		t.Errorf("title = %q", got.Title)
	}
	if got := create(t, "--title=--help"); got.Title != "--help" {
		t.Errorf("title = %q", got.Title)
	}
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
		if core.ExitCode(err) != 2 || !strings.Contains(err.Error(), "unknown command") || out != "" {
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
			app := core.New(core.App{}, cli.New(cli.Config{Out: &bytes.Buffer{}}))
			tc.reg(app)
			err := app.Build()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestCommandWithoutCLISkipped(t *testing.T) {
	app := core.New(core.App{}, cli.New(cli.Config{Out: &bytes.Buffer{}}), stubChannel{})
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
		app := core.New(core.App{}, cli.New(cli.Config{Out: &bytes.Buffer{}}), mcp.New(mcp.Config{}))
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
		app := core.New(core.App{}, cli.New(cli.Config{Out: buf}))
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
	app := core.New(core.App{}, cli.New(cli.Config{Out: buf}))
	app.With(func(ctx context.Context, in mwIn, next core.Next) core.NoErrors {
		gotEnv, gotMwSecond = in.Env, in.Second
		err := next(ctx)
		return err
	}).CLI("run").Command(func(_ context.Context, in cmdIn) (cmdIn, core.NoErrors) {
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

func TestHelpIncludesMCPAndPrefixSuggestsSubcommands(t *testing.T) {
	buf := &bytes.Buffer{}
	app := core.New(core.App{}, cli.New(cli.Config{Out: buf}), mcp.New(mcp.Config{}))
	app.CLI("todo create").Doc(core.Doc{
		Summary:     "Create a todo",
		Description: "Creates and stores a new todo item.",
	}).Command(func(_ context.Context, in createIn) (createOut, core.NoErrors) {
		return createOut(in), nil
	})
	app.CLI("todo list").Command(func(_ context.Context, in listIn) (listOut, core.NoErrors) {
		return listOut{"list", in.Filter}, nil
	})

	for _, args := range [][]string{{"--help"}, {"help"}, {"help", "mcp"}, {"mcp", "--help"}, {"mcp", "-help"}, {"mcp", "-h"}} {
		buf.Reset()
		if err := app.Exec(t.Context(), args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if !strings.Contains(buf.String(), "mcp") {
			t.Fatalf("%v: missing mcp in help output:\n%s", args, buf.String())
		}
	}

	buf.Reset()
	if err := app.Exec(t.Context(), "todo", "create", "--help"); err != nil {
		t.Fatalf("todo create --help: %v", err)
	}
	if !strings.Contains(buf.String(), "Creates and stores a new todo item.") {
		t.Fatalf("missing Doc.Description in command help:\n%s", buf.String())
	}

	buf.Reset()
	err := app.Exec(t.Context(), "todo")
	if core.ExitCode(err) != 2 || !strings.Contains(err.Error(), "unknown command: todo") ||
		!strings.Contains(err.Error(), "todo create") || !strings.Contains(err.Error(), "todo list") {
		t.Fatalf("prefix err = %v", err)
	}
}

func TestCompactHelpSuggestionsAndStyledFormatting(t *testing.T) {
	type bigInput struct {
		Alpha   string `json:"alpha" validate:"required"`
		Bravo   string `json:"bravo"`
		Charlie string `json:"charlie"`
		Delta   string `json:"delta"`
		Echo    string `json:"echo"`
		Foxtrot string `json:"foxtrot"`
		Golf    string `json:"golf"`
	}
	buf := &bytes.Buffer{}
	app := core.New(core.App{}, cli.New(cli.Config{Out: buf}), mcp.New(mcp.Config{}))
	app.CLI("todo create").Doc(core.Doc{Summary: "Create a todo"}).
		Command(func(_ context.Context, in createIn) (createOut, core.NoErrors) {
			return createOut(in), nil
		})
	app.CLI("todo summary").Doc(core.Doc{Summary: "Summarize todos"}).
		Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
	app.CLI("release check").Doc(core.Doc{
		Summary:     "Validate release metadata",
		Description: "Checks semver, hosts, and bounds.",
	}).Command(func(context.Context, bigInput) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	})

	// Multi-command --help collapses long optional flag lists.
	if err := app.Exec(t.Context(), "--help"); err != nil {
		t.Fatalf("--help: %v", err)
	}
	multiHelp := buf.String()
	if !strings.Contains(multiHelp, "release check --alpha ... [+6 flags]") {
		t.Fatalf("expected compact release check usage in --help:\n%s", multiHelp)
	}
	if strings.Contains(multiHelp, "--foxtrot") {
		t.Fatalf("multi-command --help unexpectedly expanded optional flags:\n%s", multiHelp)
	}

	// Single-command --help expands all flags and includes Doc.Description.
	buf.Reset()
	if err := app.Exec(t.Context(), "release", "check", "--help"); err != nil {
		t.Fatalf("release check --help: %v", err)
	}
	singleHelp := buf.String()
	if !strings.Contains(singleHelp, "--foxtrot") || !strings.Contains(singleHelp, "Checks semver, hosts, and bounds.") {
		t.Fatalf("single command --help missing full flags/description:\n%s", singleHelp)
	}

	// Suffix and typo suggestions.
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"summary"}, "todo summary"},
		{[]string{"check", "--alpha", "x"}, "release check"},
		{[]string{"todo", "creat"}, "todo create"},
		{[]string{"todo", "summry"}, "todo summary"},
	} {
		err := app.Exec(t.Context(), tc.args...)
		if core.ExitCode(err) != 2 || !strings.Contains(err.Error(), "Did you mean:") || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%v err = %v, want suggestion %q", tc.args, err, tc.want)
		}
	}

	// Unrelated unknown command gives no spurious Did you mean block.
	err := app.Exec(t.Context(), "nope")
	if core.ExitCode(err) != 2 || strings.Contains(err.Error(), "Did you mean:") {
		t.Fatalf("unrelated unknown err = %v", err)
	}
}

type csvList []string

func (c *csvList) UnmarshalText(b []byte) error {
	*c = strings.Split(string(b), ",")
	return nil
}

type sliceKindsIn struct {
	Tags *[]string `json:"tags"`
	IDs  csvList   `json:"ids"`
}

func TestSliceFlagKinds(t *testing.T) {
	run := func(args ...string) (string, error) {
		buf := &bytes.Buffer{}
		app := core.New(core.App{}, cli.New(cli.Config{Out: buf}))
		app.CLI("tag").Command(func(_ context.Context, in sliceKindsIn) (sliceKindsIn, core.NoErrors) {
			return in, nil
		})
		err := app.Exec(t.Context(), append([]string{"tag"}, args...)...)
		return buf.String(), err
	}
	out, err := run("--tags", "a", "--tags", "b", "--ids", "1,2")
	var got struct {
		Tags []string `json:"tags"`
		IDs  []string `json:"ids"`
	}
	if err != nil || json.Unmarshal([]byte(out), &got) != nil || !slices.Equal(got.Tags, []string{"a", "b"}) || !slices.Equal(got.IDs, []string{"1", "2"}) {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if _, err := run("--ids", "1", "--ids", "2"); err == nil || !strings.Contains(err.Error(), "--ids specified more than once") {
		t.Fatalf("repeated TextUnmarshaler slice err = %v", err)
	}
}

type signedIn struct {
	Offset int           `json:"offset"`
	Shift  time.Duration `json:"shift"`
	Ratio  float64       `json:"ratio"`
}

func TestSingleDashTokens(t *testing.T) {
	buf := &bytes.Buffer{}
	app := core.New(core.App{}, cli.New(cli.Config{Out: buf}))
	app.CLI("move").Command(func(_ context.Context, in signedIn) (signedIn, core.NoErrors) {
		return in, nil
	})
	if err := app.Exec(t.Context(), "move", "-5", "-1h", "-.5"); err != nil {
		t.Fatalf("negative positionals: %v", err)
	}
	if out := buf.String(); !strings.Contains(out, `"offset": -5`) || !strings.Contains(out, `"shift": "-1h0m0s"`) || !strings.Contains(out, `"ratio": -0.5`) {
		t.Fatalf("out = %s", out)
	}

	if got := create(t, "-title", "Milk", "-dryRun"); got.Title != "Milk" || !got.DryRun {
		t.Fatalf("single-dash known flags = %+v", got)
	}
	for want, args := range map[string][]string{
		"unknown flag --titel": {"-titel", "Milk"},
		"unknown flag --y":     {"Milk", "-y"},
	} {
		_, err := exec(t, append([]string{"todo", "create"}, args...)...)
		if core.ExitCode(err) != 2 || err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%q err = %v, want %q", args, err, want)
		}
	}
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

func TestPlainSingleHelpSections(t *testing.T) {
	buf := &bytes.Buffer{}
	app := core.New(core.App{}, cli.New(cli.Config{Out: buf, In: strings.NewReader("")}))
	app.CLI("db reset").Doc(core.Doc{Summary: "Reset database", Description: "Drops every table."}).
		Set(cli.Confirm, "Reset?").
		Command(func(context.Context, createIn) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
	if err := app.Exec(t.Context(), "db", "reset", "--help"); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		"db reset  Reset database", "Drops every table.", "Usage:", "db reset --title ...",
		"Flags:", "--title", "string", "required", "[]string", "optional", "duration",
		"--trace-id", "flag only", "--yes", "skip interactive confirmation prompt",
		"Confirmation:", "pass --yes to skip",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("plain help missing %q:\n%s", want, out)
		}
	}
	if strings.ContainsRune(out, 0x1b) {
		t.Fatalf("plain help contains escapes:\n%s", out)
	}
}

package cli_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
)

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

func TestHelpIncludesMCPAndPrefixSuggestsSubcommands(t *testing.T) {
	buf := &bytes.Buffer{}
	app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: buf}), mcp.New(mcp.Config{}))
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
	app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: buf}), mcp.New(mcp.Config{}))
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

func TestPlainSingleHelpSections(t *testing.T) {
	buf := &bytes.Buffer{}
	app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: buf, In: strings.NewReader("")}))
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

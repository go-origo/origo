package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/term"
)

func TestStyledHelpAndSuggestionRendering(t *testing.T) {
	type opts struct {
		Title string `json:"title" validate:"required"`
		Force bool   `json:"force"`
	}
	c := New(Config{})
	app := boot.New(core.App{}, c)
	app.Set(Confirm, "Proceed?").CLI("todo reset").Doc(core.Doc{
		Summary:     "Reset todos",
		Description: "Clears all items when confirmed.",
	}).Command(func(context.Context, opts) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}

	multi := formatHelp("", nil, c.cmds, builtins{mcp: true}, false, true, c.theme)
	for _, want := range []string{"╭", "╰", term.Brand, term.Cyan, "origo", "CLI", "todo reset", "mcp", `Run "<command> --help"`} {
		if !strings.Contains(multi, want) {
			t.Fatalf("styled multi help missing %q:\n%s", want, multi)
		}
	}

	single := formatHelp("", c.cmds[0].words, c.cmds, builtins{}, true, true, c.theme)
	for _, want := range []string{"╭", "Clears all items", "Flags:", "--title", "required", "--force", "bool", "Confirmation:", term.Pink} {
		if !strings.Contains(single, want) {
			t.Fatalf("styled single help missing %q:\n%s", want, single)
		}
	}

	sugOut := formatSuggestionsError([]string{"reset"}, c.suggest([]string{"reset"}))
	for _, want := range []string{"Did you mean:", "todo reset", "Reset todos"} {
		if !strings.Contains(sugOut, want) {
			t.Fatalf("suggestion missing %q:\n%s", want, sugOut)
		}
	}
	if strings.Contains(sugOut, "\x1b") {
		t.Fatalf("suggestion must be plain text:\n%q", sugOut)
	}

	if ok := c.Help(channel.Key{}, []string{"nope", "--help"}); ok {
		t.Fatal("unknown prefix --help should return false")
	}
}

func TestCustomColorScheme(t *testing.T) {
	c := New(Config{ColorScheme: func(ld LightDarkFunc) ColorScheme {
		return ColorScheme{Title: "#ff0000", Flag: ld("1", "2")}
	}})
	if c.theme.title != "\x1b[38;2;255;0;0m" {
		t.Fatalf("title = %q", c.theme.title)
	}
	if c.theme.flag != term.ColorCode("1") && c.theme.flag != term.ColorCode("2") {
		t.Fatalf("flag = %q", c.theme.flag)
	}
	if c.theme.muted != New(Config{}).theme.muted {
		t.Fatal("unset fields must keep defaults")
	}
}

func TestStyledHelpName(t *testing.T) {
	c := New(Config{Name: "todoapp"})
	app := boot.New(core.App{}, c)
	app.CLI("ping").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	out := formatHelp(c.name, nil, c.cmds, builtins{}, false, true, c.theme)
	if !strings.Contains(out, "todoapp") || strings.Contains(out, "origo") {
		t.Fatalf("styled help title:\n%s", out)
	}
}

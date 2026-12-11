package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
)

func newListingApp(t *testing.T) (*core.App, *bytes.Buffer) {
	t.Helper()
	buf := &bytes.Buffer{}
	app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: buf}), web.New(web.Config{}), mcp.New(mcp.Config{}))
	noop := func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil }
	app.HTTP("POST /todos").CLI("todo create").MCP("todo_create").
		Doc(core.Doc{Summary: "Create a todo\twith\nnewlines"}).Command(noop)
	todos := app.HTTP("/admin").CLI("admin").Branch()
	todos.HTTP("DELETE /users").CLI("ban").Command(noop)
	app.MCP("search").Command(noop)
	app.Command(noop) // Call only: not part of the listing.
	return app, buf
}

func TestCommandsTable(t *testing.T) {
	app, buf := newListingApp(t)
	if err := app.Exec(t.Context(), "commands"); err != nil {
		t.Fatal(err)
	}
	want := "" +
		"HTTP                 CLI          MCP          SUMMARY\n" +
		"POST /todos          todo create  todo_create  Create a todo with newlines\n" +
		"DELETE /admin/users  admin ban    -\n" +
		"-                    -            search\n"
	if got := buf.String(); got != want {
		t.Fatalf("table:\n%s\nwant:\n%s", got, want)
	}
}

func TestCommandsJSON(t *testing.T) {
	app, buf := newListingApp(t)
	if err := app.Exec(t.Context(), "commands", "--json"); err != nil {
		t.Fatal(err)
	}
	var got []struct {
		Summary  string            `json:"summary"`
		At       string            `json:"at"`
		Bindings map[string]string `json:"bindings"`
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("%v: %s", err, buf)
	}
	if len(got) != 3 {
		t.Fatalf("rows = %d: %s", len(got), buf)
	}
	if b := got[0].Bindings; b["http"] != "POST /todos" || b["cli"] != "todo create" || b["mcp"] != "todo_create" || len(b) != 3 {
		t.Fatalf("first bindings = %v", b)
	}
	if !strings.HasPrefix(got[0].At, "commands_test.go:") || got[0].Summary == "" {
		t.Fatalf("first row = %+v", got[0])
	}
	if b := got[2].Bindings; len(b) != 1 || b["mcp"] != "search" || got[2].Summary != "" {
		t.Fatalf("last row = %+v", got[2])
	}
	if !strings.Contains(buf.String(), "\n\t") {
		t.Fatalf("JSON is not indented: %s", buf)
	}
}

func TestCommandsWithNoReachableCommands(t *testing.T) {
	buf := &bytes.Buffer{}
	app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: buf}))
	app.Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
	if err := app.Exec(t.Context(), "commands", "--json"); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(buf.String()); got != "[]" {
		t.Fatalf("got %q", got)
	}
	buf.Reset()
	if err := app.Exec(t.Context(), "commands"); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); got != "CLI\n" {
		t.Fatalf("got %q", got)
	}
}

func TestCommandsBadArgument(t *testing.T) {
	app, _ := newListingApp(t)
	err := app.Exec(t.Context(), "commands", "--yaml")
	e, ok := errors.AsType[*core.Error](err)
	if !ok || e.Code != "invalid_args" || !strings.Contains(e.Message, "usage: commands [--json]") {
		t.Fatalf("err = %v", err)
	}
}

func TestCommandsHelp(t *testing.T) {
	for _, args := range [][]string{{"help", "commands"}, {"commands", "--help"}, {"commands", "-h"}, {"help", "commands", "--help"}} {
		app, buf := newListingApp(t)
		if err := app.Exec(t.Context(), args...); err != nil {
			t.Fatalf("%q: %v", args, err)
		}
		if got := buf.String(); got != "commands [--json]  List every command and its channel bindings\n" {
			t.Fatalf("%q: %q", args, got)
		}
	}
	app, buf := newListingApp(t)
	if err := app.Exec(t.Context(), "help"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "commands [--json]") || !strings.Contains(buf.String(), "\n  mcp") {
		t.Fatalf("overview:\n%s", buf)
	}
	buf.Reset()
	if err := app.Exec(t.Context(), "help", "admin"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "commands [--json]") {
		t.Fatalf("prefix help lists commands:\n%s", buf)
	}
}

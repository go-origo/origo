package origotest_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/origotest"
)

func TestNewBuildsTheAppWithoutRunningIt(t *testing.T) {
	var out bytes.Buffer
	app := origotest.New(origo.Options[core.App]{
		Config: origo.Config{CLI: &cli.Config{Out: &out}},
		Routes: func(app *core.App) {
			app.CLI("ping").Command(func(context.Context, core.NoInput) (string, core.NoErrors) { return "pong", nil })
		},
	})
	if err := app.Exec(t.Context(), "ping"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "pong") {
		t.Fatalf("output = %q", out.String())
	}
}

package cli_test

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
)

func FuzzCLIParse(f *testing.F) {
	type input struct {
		Name  string        `json:"name" validate:"required"`
		Delay time.Duration `json:"delay"`
		Tags  []string      `json:"tags"`
		Force bool          `json:"force"`
		Token string        `cli:"flag=token"`
	}
	commandLine := cli.New(cli.Config{Out: io.Discard})
	app := boot.New(core.App{}, commandLine)
	app.CLI("job create").Command(func(_ context.Context, in input) (string, core.NoErrors) { return in.Name, nil })
	app.CLI("job list").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	})
	if err := app.Build(); err != nil {
		f.Fatal(err)
	}
	for _, args := range []string{
		"", "help\x00job", "--help", "job\x00-h", "job\x00create\x00--help",
		"job\x00create\x00draft\x00--force\x00--delay=1s\x00--tags=blue\x00--tags\x00green\x00--token=abc",
		"job\x00create\x00--unknown", "job\x00create\x00--delay", "job\x00create\x00--\x00--help",
	} {
		f.Add(args)
	}
	f.Fuzz(func(t *testing.T, encoded string) {
		var args []string
		if encoded != "" {
			args = strings.Split(encoded, "\x00")
		}
		commandLine.Help(channel.Key{}, args)
		_, _ = commandLine.Main(channel.Key{}, t.Context(), args)
	})
}

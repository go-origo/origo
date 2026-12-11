package cli

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

type benchJob struct {
	Name     string        `json:"name" validate:"required,min=3"`
	Tags     []string      `json:"tags"`
	Delay    time.Duration `json:"delay" validate:"gte=10ms"`
	Priority int           `json:"priority" validate:"gte=1,lte=5"`
	DryRun   bool          `json:"dryRun"`
	Trace    string        `cli:"flag=trace-id"`
}

var benchArgs = []string{"job", "create", "nightly", "--tags", "a", "--tags=b", "--delay=100ms", "--priority", "3", "--dryRun", "--trace-id", "t-1"}

func benchCLI(b *testing.B) (*core.App, *CommandLine) {
	b.Helper()
	c := New(Config{Out: io.Discard, Err: io.Discard})
	app := core.New(channel.Key{}, core.App{}, c)
	app.CLI("job create").Command(func(_ context.Context, in benchJob) (string, core.NoErrors) { return in.Name, nil })
	app.CLI("job list").Command(func(context.Context, core.NoInput) ([]string, core.NoErrors) { return nil, nil })
	if err := app.Build(); err != nil {
		b.Fatal(err)
	}
	return app, c
}

func BenchmarkCLI_Parse(b *testing.B) {
	_, c := benchCLI(b)
	b.ReportAllocs()
	for b.Loop() {
		cmd, rest := c.find(benchArgs)
		if _, _, _, _, err := cmd.parse(rest); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCLI_Exec(b *testing.B) {
	app, _ := benchCLI(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if err := app.Exec(ctx, benchArgs...); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCLI_UnknownFlag(b *testing.B) {
	app, _ := benchCLI(b)
	ctx := b.Context()
	args := []string{"job", "create", "nightly", "--priorty", "3"}
	b.ReportAllocs()
	for b.Loop() {
		if err := app.Exec(ctx, args...); core.ExitCode(err) != 2 {
			b.Fatal(err)
		}
	}
}

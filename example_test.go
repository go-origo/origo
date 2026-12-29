package origo_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/web"
)

type GreetInput struct {
	Name string `json:"name"`
}

type Greeting struct {
	Message string `json:"message"`
}

func Greet(_ context.Context, in GreetInput) (Greeting, core.NoErrors) {
	return Greeting{Message: "Hello, " + in.Name + "!"}, nil
}

func ExampleRun() {
	origo.Run(origo.Options[core.App]{
		Name:    "greetings",
		Version: "1.0.0",
		// MCP, WS and cron are not listed, so nothing calls the app through them.
		Channels: []core.Channel{
			web.New(web.Config{}),
			cli.New(cli.Config{}),
		},
		Register: func(app *core.App) {
			app.HTTP("POST /greet").CLI("greet").Command(Greet)
		},
	})
}

func ExampleNew() {
	var out bytes.Buffer
	app, err := origo.New(origo.Options[core.App]{
		Config: origo.Config{
			Channels: []core.Channel{cli.New(cli.Config{Out: &out})},
		},
		Register: func(app *core.App) {
			app.CLI("greet").Command(Greet)
		},
	})
	if err != nil {
		panic(err)
	}
	if err := app.Exec(context.Background(), "greet", "--name", "Ada"); err != nil {
		panic(err)
	}
	fmt.Print(out.String())
	// Output:
	// {
	// 	"message": "Hello, Ada!"
	// }
}

var errIndex = errors.New("the index is offline")

// Report sends an error that the app handles to the log, to Config.Errors.Report and to
// the modules that take errors.
func ExampleReport() {
	slog.SetDefault(slog.New(slog.DiscardHandler))
	app, err := origo.New(origo.Options[core.App]{
		Config: origo.Config{
			Channels: []core.Channel{cli.New(cli.Config{Out: io.Discard})},
			Errors: origo.Errors{Report: func(ctx context.Context, err error) {
				fmt.Printf("%s: %v\n", core.Current(ctx).Command, err)
			}},
		},
		Register: func(app *core.App) {
			app.CLI("posts:save").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				if err := errIndex; err != nil {
					origo.Report(ctx, fmt.Errorf("index the post: %w", err))
				}
				return core.NoOutput{}, nil // the post is saved
			})
		},
	})
	if err != nil {
		panic(err)
	}
	if err := app.Exec(context.Background(), "posts:save"); err != nil {
		panic(err)
	}
	// Output: posts:save: index the post: the index is offline
}

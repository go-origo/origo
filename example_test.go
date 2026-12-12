package origo_test

import (
	"bytes"
	"context"
	"fmt"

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
		Config: origo.Config{
			App:  origo.AppConfig{Name: "greetings", Version: "1.0.0"},
			HTTP: &web.Config{},
			CLI:  &cli.Config{},
			// MCP, WS and Cron are nil, so the app has no such channels.
		},
		Routes: func(app *core.App) {
			app.HTTP("POST /greet").CLI("greet").Command(Greet)
		},
	})
}

func ExampleNew() {
	var out bytes.Buffer
	app, err := origo.New(origo.Options[core.App]{
		Config: origo.Config{
			CLI: &cli.Config{Out: &out},
		},
		Routes: func(app *core.App) {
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

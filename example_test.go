package origo_test

import (
	"context"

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

package origo_test

import (
	"fmt"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/web"
)

func ExampleNew() {
	app := origo.New(core.App{}, origo.Config{
		App:  origo.AppConfig{Name: "Greetings", Version: "1.0.0"},
		HTTP: &web.Config{},
		CLI:  &cli.Config{},
		// MCP, WS and Cron are nil, so the app has no such channels.
	})
	app.HTTP("POST /greet").CLI("greet").Command(greet)
	fmt.Println(app.Build())
	// Output: <nil>
}

func ExampleRun() {
	opts := origo.Options[core.App]{
		Config: origo.Config{HTTP: &web.Config{}, CLI: &cli.Config{}},
		Routes: func(app *core.App) {
			app.HTTP("POST /greet").CLI("greet").Command(greet)
		},
	}
	_ = opts // in main: origo.Main(opts)
}

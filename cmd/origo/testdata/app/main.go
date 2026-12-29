// Command app is the app the origo command builds in its tests.
package main

import (
	"context"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
)

type in struct {
	Name string `json:"name"`
}

func greet(_ context.Context, in in) (string, core.NoErrors) { return "hi " + in.Name, nil }

func main() {
	origo.Run(origo.Options[core.App]{
		Config:   origo.Config{Name: "testapp", Channels: []core.Channel{cli.New(cli.Config{})}},
		Env:      origo.NewEnv(nil),
		Register: func(a *core.App) { a.CLI("greet").Command(greet) },
	})
}

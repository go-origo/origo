// Package bootstrap describes the todoapp: its extensions, its configuration and its
// routes. main.go only runs it.
package bootstrap

import (
	"context"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/examples/todoapp/app"
	"github.com/go-origo/origo/examples/todoapp/auth"
	"github.com/go-origo/origo/examples/todoapp/config"
	"github.com/go-origo/origo/examples/todoapp/routes"
	"github.com/go-origo/origo/examples/todoapp/todos"
)

// Options returns the whole application for origo.Run.
func Options() origo.Options[app.App] {
	audit := core.NewLazy(func(context.Context) (string, error) {
		return "audit-ready", nil
	}, nil)
	todo := &todos.Service{Audit: audit, StorePath: config.StorePath()}
	return origo.Options[app.App]{
		Config: config.Origo(todo),
		// The only configuration besides config.Origo and .env: modules take
		// their settings here, the app never builds a configured object.
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[auth.Config](cfg).FindUser = config.FindUser
		},
		Register: func(a *app.App) { routes.Register(a, todo) },
	}
}

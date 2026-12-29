// Package bootstrap describes the app: its name, what can call it, the
// settings of its modules and its commands. main.go only runs it.
package bootstrap

import (
	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/database/migrate"
	_ "github.com/go-origo/origo/database/postgres" // the driver of DATABASE_URL
	"github.com/go-origo/origo/web"

	"github.com/go-origo/origo/examples/blogapp/app"
	"github.com/go-origo/origo/examples/blogapp/database/migrations"
	"github.com/go-origo/origo/examples/blogapp/routes"
)

// Options returns the whole app for origo.Run. Environment variables such as
// APP_NAME and HTTP_ADDR override it: see .env.example.
func Options() origo.Options[app.App] {
	return origo.Options[app.App]{
		Name:    "blogapp",
		Version: "0.1.0",
		// Channels lists everything that can call the app.
		Channels: []core.Channel{
			web.New(web.Config{Addr: "127.0.0.1:8080", Docs: &web.DocsConfig{}}),
			cli.New(cli.Config{}),
		},
		// Configure is where modules take their settings, after the environment.
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[migrate.Options](cfg).Migrations = migrations.All
		},
		Register: routes.Register,
	}
}

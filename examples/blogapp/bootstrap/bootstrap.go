// Package bootstrap describes the app: its type, its configuration and its
// routes. main.go only runs it.
package bootstrap

import (
	"github.com/go-origo/origo"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/postgres"

	"github.com/go-origo/origo/examples/blogapp/app"
	"github.com/go-origo/origo/examples/blogapp/config"
	"github.com/go-origo/origo/examples/blogapp/database/migrations"
	"github.com/go-origo/origo/examples/blogapp/models"
	"github.com/go-origo/origo/examples/blogapp/routes"
)

// Options returns the whole app for origo.Run.
func Options() origo.Options[app.App] {
	return origo.Options[app.App]{
		App: app.App{Commands: migrate.New[app.App](migrate.Options{
			Migrations: migrations.All,
			// Environment is empty, so migrate asks before it writes; set it from
			// your deployment, such as "local", once you know where the app runs.
		})},
		Config: config.Origo(),
		// Configure is where modules take their settings: .env and the process
		// environment are applied before it.
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[db.Config](cfg)
			// Models lists every model: origo make:model prints the line to add.
			c.Models = []db.Model{model.Of[models.Post]()}
			// DATABASE_URL selects the database; without it the app starts and
			// the database stays off.
			if c.URL != "" {
				c.Drivers = []db.Driver{postgres.Driver}
			}
		},
		Routes: routes.Register,
	}
}

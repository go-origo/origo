// Package bootstrap describes the app. Passkeys need nothing here.
package bootstrap

import (
	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/postgres"
	"github.com/go-origo/origo/database/sqlite"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/session"
	"github.com/go-origo/origo/session/redis"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"

	"github.com/go-origo/origo/auth/passkeys/internal/passkeyse2e/app"
	"github.com/go-origo/origo/auth/passkeys/internal/passkeyse2e/migrations"
	"github.com/go-origo/origo/auth/passkeys/internal/passkeyse2e/models"
	"github.com/go-origo/origo/auth/passkeys/internal/passkeyse2e/routes"
)

// Options returns the whole app for origo.Run.
func Options() origo.Options[app.App] {
	return origo.Options[app.App]{
		App: app.App{Migrations: migrate.New[app.App](migrate.Options{Migrations: migrations.All})},
		Config: origo.Config{
			Name:     "notes",
			Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{Path: "/mcp"}), ws.New(ws.Config{})},
		},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[db.Config](cfg)
			c.Models = []db.Model{model.Of[models.User]()}
			c.Drivers = []db.Driver{sqlite.Driver, postgres.Driver}
			origo.Section[session.Config](cfg).Drivers = []session.Driver{redis.Driver}
		},
		Routes: routes.Register,
	}
}

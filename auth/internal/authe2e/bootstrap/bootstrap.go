// Package bootstrap describes the app.
package bootstrap

import (
	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/cli"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/postgres"
	"github.com/go-origo/origo/database/sqlite"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/session"
	sessiondb "github.com/go-origo/origo/session/database"
	sessionredis "github.com/go-origo/origo/session/redis"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"

	"github.com/go-origo/origo/auth/internal/authe2e/apitokens"
	"github.com/go-origo/origo/auth/internal/authe2e/app"
	"github.com/go-origo/origo/auth/internal/authe2e/migrations"
	"github.com/go-origo/origo/auth/internal/authe2e/models"
	"github.com/go-origo/origo/auth/internal/authe2e/routes"
)

// Options returns the whole app for origo.Run.
func Options() origo.Options[app.App] {
	return origo.Options[app.App]{
		App: app.App{Migrations: migrate.New[app.App](migrate.Options{Migrations: migrations.All})},
		Config: origo.Config{
			App:  origo.AppConfig{Name: "blog"},
			HTTP: &web.Config{}, CLI: &cli.Config{}, MCP: &mcp.Config{Path: "/mcp"}, WS: &ws.Config{},
		},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[db.Config](cfg)
			c.Models = []db.Model{model.Of[models.User](), model.Of[models.Post](), model.Of[models.SocialAccount]()}
			c.Drivers = []db.Driver{sqlite.Driver, postgres.Driver}
			origo.Section[session.Config](cfg).Drivers = []session.Driver{sessiondb.Driver, sessionredis.Driver}
			// Without this line users log in with the session only.
			origo.Section[auth.Config](cfg).Guard = auth.Via(apitokens.User).OrSession()
		},
		Routes: routes.Register,
	}
}

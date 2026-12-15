// Package app declares the app type: origo core plus the extensions it uses.
package app

import (
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/database/migrate"
)

// App is the type every command is registered on.
type App struct {
	core.Core[App]
	// Commands adds migrate, migrate:status, db:seed and migrate:fresh to the CLI.
	migrate.Commands[App]
}

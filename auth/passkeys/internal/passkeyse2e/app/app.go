// Package app declares the type of the app.
package app

import (
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/database/migrate"

	"github.com/go-origo/origo/auth/passkeys/internal/passkeyse2e/models"
)

// App is the app: its user is models.User.
type App struct {
	core.Core[App]
	auth.Auth[App, models.User]
	Migrations
}

// Migrations is an alias so that the embedded field is not called Commands, which would
// hide Core.Commands from origotest.New.
type Migrations = migrate.Commands[App]

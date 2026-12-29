// Package app declares the type of the app.
package app

import (
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/auth/passkeys/internal/passkeyse2e/models"
)

// App is the app: its user is models.User.
type App struct {
	core.Core[App]
	auth.Auth[App, models.User]
}

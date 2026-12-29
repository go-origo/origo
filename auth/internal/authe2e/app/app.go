// Package app declares the type of the app.
package app

import (
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/grpc"

	"github.com/go-origo/origo/auth/internal/authe2e/models"
)

// App is the app: its user is models.User.
type App struct {
	core.Core[App]
	grpc.Services[App]
	auth.Auth[App, models.User]
}

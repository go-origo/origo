// Package app declares which extensions the todoapp application uses.
package app

import (
	"github.com/origo-go/origo/core"
	"github.com/origo-go/origo/examples/todoapp/auth"
	"github.com/origo-go/origo/examples/todoapp/money"
	"github.com/origo-go/origo/examples/todoapp/ops"
)

// App composes origo core with auth, ops, and money extensions.
type App struct {
	core.Core[App]
	auth.Auth[App]
	ops.Ops[App]
	money.Support[App]
}

// New constructs an App with extension configurations and transport channels.
func New(authConfig auth.Config, channels ...core.Channel) *App {
	return core.New(App{Auth: auth.New[App](authConfig)}, channels...)
}

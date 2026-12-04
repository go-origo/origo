// Package app declares which extensions the todoapp application uses.
package app

import (
	"github.com/gowuwu/gowuwu/core"
	"github.com/gowuwu/gowuwu/examples/todoapp/auth"
	"github.com/gowuwu/gowuwu/examples/todoapp/money"
	"github.com/gowuwu/gowuwu/examples/todoapp/ops"
)

// App composes gowuwu core with auth, ops, and money extensions.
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

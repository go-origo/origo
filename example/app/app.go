// Package app says which extensions the app has. Only main needs it.
package app

import (
	"example.com/todoapp/auth"
	"example.com/todoapp/money"
	"example.com/todoapp/ops"
	"github.com/gowuwu/gowuwu"
)

type App struct {
	gowuwu.Core[App]
	auth.Auth[App] // .WithAuth(), .WithRole(), .Public() and ext:"auth"
	ops.Ops[App]   // .WithLog(), .WithLimit() and .WithOps()
	money.Support[App]
}

// New gives each extension its config, once.
func New(authConfig auth.Config, channels ...gowuwu.Channel) *App {
	return gowuwu.New(App{Auth: auth.New[App](authConfig)}, channels...)
}

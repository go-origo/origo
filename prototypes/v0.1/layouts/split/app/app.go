// Package app declares App and Ctx. It doesn't import any command.
package app

import (
	"example.com/auth"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/web"
)

type App struct {
	gowuwu.App[App]
	web.Routes[App]
	auth.Auth[App]
}

type Ctx[In any] = gowuwu.AppCtx[App, In]

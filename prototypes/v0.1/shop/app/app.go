package app

import (
	"example.com/auth"
	"example.com/lang"
	"example.com/timeout"
	"example.com/zone"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/web"
)

type App struct {
	gowuwu.App[App]
	web.Routes[App]
	lang.Langs[App]
	auth.Auth[App]
	zone.Zones[App]
	timeout.Timeouts[App]
}

// Written once. It doesn't change when you add an extension.
type Ctx[In any] = gowuwu.AppCtx[App, In]

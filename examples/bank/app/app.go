package app

import (
	"example.com/bank/session"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

type App struct {
	gowuwu.App[App]
	web.Routes[App]
	cli.CommandLine[App]
	mcp.Tools[App]
	session.Sessions[App]
}

type Ctx[In any] = gowuwu.AppCtx[App, In]

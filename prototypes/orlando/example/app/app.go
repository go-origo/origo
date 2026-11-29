package app

import (
	"example.com/todoapp/auth"
	"example.com/todoapp/topic"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/cron"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

type App struct {
	gowuwu.Core[App]
	web.Routes[App]
	cli.CommandLine[App]
	mcp.Tools[App]
	cron.Jobs[App]
	topic.Topics[App]
	auth.Auth[App]
}

type Ctx[In any] = gowuwu.AppCtx[App, In]

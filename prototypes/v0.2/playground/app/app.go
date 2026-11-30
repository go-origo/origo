// Package app says which channels and extensions the playground uses. It is a package of its
// own so that todos and teams can import Ctx without an import cycle.
package app

import (
	"example.com/playground/auth"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/cron"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

type App struct {
	gowuwu.Core[App]
	web.Routes[App]      // .Get, .Post, Handle, Mount
	cli.CommandLine[App] // .CLI()
	mcp.Tools[App]       // .MCP()
	cron.Jobs[App]       // .Cron()
	auth.Auth[App]       // .SignedIn() and c.Ext().MustUser()
}

type Ctx[In any] = gowuwu.AppCtx[App, In]

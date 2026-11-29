package main

import (
	"log/slog"
	"time"

	"example.com/todoapp/auth"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/cron"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

type App struct {
	gowuwu.App[App]
	web.Routes[App]
	cli.CommandLine[App]
	mcp.Tools[App]
	cron.Jobs[App]
	auth.Auth[App]
}

type Ctx[In any] = gowuwu.AppCtx[App, In]

func logCalls(g *gowuwu.Group) {
	g.Each(func(cmd *gowuwu.Command) error {
		cmd.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
			start := time.Now()
			err := next(c)
			slog.Info(cmd.Name, "channel", c.Channel(), "took", time.Since(start), "err", err)
			return err
		})
		return nil
	})
}

func newApp(db *DB, todos *Todos) *App {
	app := gowuwu.NewApp[App](
		web.Config{Addr: ":8080"},
		auth.Config{FindUser: db.FindUser},
	)
	app.Use(logCalls)
	app.Add(todos.Cleanup).CLI().Cron("0 3 * * *")

	g := app.Group().Path("/todos")
	g.Add(todos.List).Get("").CLI().MCP(mcp.ReadOnly)
	g.Add(todos.Create).Post("").Status(201).SignedIn().CLI()
	g.Add(todos.Import).Post("/import").SignedIn().CLI()
	g.Add(todos.Export).Get("/export")

	one := g.Group().Path("/{id}").Errors(ErrNotFound)
	one.Add(todos.Get).Get("").CLI()
	one.Add(todos.Update).Put("").CLI().MCP()
	one.Add(todos.Delete).Delete("").CLI()

	app.Mount("POST /mcp", app.MCPHandler())
	return app
}

func main() {
	db := OpenDB()
	newApp(db, &Todos{db}).Run()
}

package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"example.com/auth"
	"example.com/lang"
	"example.com/timeout"
	"example.com/trpc"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/cron"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

type App struct {
	gowuwu.App[App]
	web.Routes[App]       // .Get, .Post, .Path, .Status...
	cli.CommandLine[App]  // .CLI
	mcp.Tools[App]        // .MCP
	trpc.Procedures[App]  // .TRPC, from the community
	cron.Jobs[App]        // .Cron
	timeout.Timeouts[App] // .Timeout
	auth.Auth[App]        // .SignedIn, c.Ext().User, c.Ext().MustUser
	lang.Langs[App]       // c.Ext().Lang
}

// Ctx is what every command of this app takes. It doesn't change when you add an extension.
type Ctx[In any] = gowuwu.AppCtx[App, In]

func logCalls(g *gowuwu.Group) {
	g.Each(func(cmd *gowuwu.Command) error {
		cmd.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
			start := time.Now()
			err := next(c)
			slog.Debug(cmd.Name, "channel", c.Channel(), "took", time.Since(start), "err", err)
			return err
		})
		return nil
	})
}

func newApp(db *DB, todos *Todos) *App {
	app := gowuwu.NewApp[App](auth.Config{FindUser: db.FindUser})
	app.Use(logCalls)
	app.Add(todos.Cleanup).CLI().Cron("0 3 * * *") // no HTTP

	g := app.Group().Path("/todos").Timeout(5 * time.Second)
	g.Add(todos.List).Get("").CLI().MCP(mcp.ReadOnly).TRPC()
	g.Add(todos.Create).Post("").Status(201).SignedIn().CLI().TRPC()
	g.Add(todos.Import).Post("/import").SignedIn().CLI()
	g.Add(todos.Export).Get("/export").Timeout(time.Minute)

	one := g.Group().Path("/{id}").Errors(ErrNotFound)
	one.Add(todos.Get).Get("").CLI()
	one.Add(todos.Update).Put("").CLI().MCP()
	one.Add(todos.Delete).Delete("").CLI()

	app.Handle("POST /form", form(app, todos))
	app.Mount("POST /mcp", app.MCPHandler())    // MCP also over HTTP
	app.Mount("POST /trpc/", app.TRPCHandler()) // tRPC
	return app
}

// form is a normal handler. It isn't a command, so it can call one, as the same user.
func form(app *App, todos *Todos) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		todo, err := app.Call(r.Context(), todos.Create, NewTodo{Title: r.FormValue("title")})
		if err != nil {
			gowuwu.Stop(r.Context(), err) // replies as the command would: 400, 401...
		}
		http.Redirect(w, r, fmt.Sprint("/todos/", todo.ID), http.StatusSeeOther)
	}
}

func main() {
	db := OpenDB()
	newApp(db, &Todos{db}).Run()
}

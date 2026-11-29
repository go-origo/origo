package main

import (
	"context"

	"example.com/todoapp/api"
	"example.com/todoapp/app"
	"example.com/todoapp/auth"
	"example.com/todoapp/ops"
	"example.com/todoapp/todos"
	"example.com/todoapp/topic"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

func findUser(_ context.Context, token string) (auth.User, error) { return auth.User{Name: token}, nil }

func login(_ context.Context, name, password string) (string, error) {
	if password != "right" {
		return "", auth.WrongPassword{}
	}
	return name, nil
}

func routes(impl api.TodoCommands, configs ...any) *app.App {
	a := gowuwu.NewApp[app.App](append(configs, web.Config{Addr: ":8080"}, auth.Config{FindUser: findUser, Login: login})...)
	if impl != nil {
		a.Bind[api.TodoCommands](impl)
	}
	a.Use(ops.Log)
	a.Add(api.TodoCommands.Logout).Post("/logout").CLI()
	a.Add(api.TodoCommands.Sweep).Post("/sweep").Cron("@every 20ms")

	a.Command(auth.SessionCommands.SignIn).Post("/session").CLI()
	a.Command(auth.SessionCommands.Me).Get("/session").CLI()
	a.Use(todoRoutes)
	a.Mount("POST /mcp", a.MCPHandler())
	return a
}

// todoRoutes is an extension too: the app can be split in as many as needed.
func todoRoutes(a *app.App) {
	t := a.New().Path("/todos")
	t.Add(api.TodoCommands.List).Get("").CLI()
	t.Add(api.TodoCommands.Create).Post("").SignedIn().CLI().Topic("todos.new")
	t.Add(api.TodoCommands.Export).Get("/export")
	t.Add(api.TodoCommands.Get).Get("/{id}").CLI().MCP(mcp.ReadOnly)
	t.Add(api.TodoCommands.Put).Put("/{id}")
	t.Add(api.TodoCommands.Archive).Post("/{id}/archive")
	t.Add(api.TodoCommands.Delete).Delete("/{id}").CLI()
}

func main() { routes(&todos.Service{}, topic.Config{}).Run() }

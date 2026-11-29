package main

import (
	"context"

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

func routes(impl todos.TodoCommands, configs ...any) *app.App {
	a := gowuwu.NewApp[app.App](append(configs, web.Config{Addr: ":8080"}, auth.Config{FindUser: findUser, Login: login})...)
	if impl != nil {
		a.Bind[todos.TodoCommands](impl)
	}
	a.Use(ops.Log)
	a.Add(todos.TodoCommands.Logout).Post("/logout").CLI()
	a.Add(todos.TodoCommands.Sweep).Post("/sweep").Cron("@every 20ms")

	a.Command(auth.SessionCommands.SignIn).Post("/session").CLI()
	a.Command(auth.SessionCommands.Me).Get("/session").CLI()
	a.Use(todoRoutes)
	a.Mount("POST /mcp", a.MCPHandler())
	return a
}

// todoRoutes is an extension too: the app can be split in as many as needed.
func todoRoutes(a *app.App) {
	t := a.Branch().Path("/todos")
	t.Add(todos.TodoCommands.List).Get("").CLI()
	t.Add(todos.TodoCommands.Create).Post("").SignedIn().CLI().Topic("todos.new")
	t.Add(todos.TodoCommands.Export).Get("/export")
	t.Add(todos.TodoCommands.Get).Get("/{id}").CLI().MCP(mcp.ReadOnly)
	t.Add(todos.TodoCommands.Put).Put("/{id}")
	t.Add(todos.TodoCommands.Archive).Post("/{id}/archive")
	t.Add(todos.TodoCommands.Delete).Delete("/{id}").CLI()
}

func main() { routes(&todos.Service{}, topic.Config{}).Run() }

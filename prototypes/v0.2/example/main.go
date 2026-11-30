package main

import (
	"context"

	"example.com/todoapp/app"
	"example.com/todoapp/auth"
	"example.com/todoapp/ops"
	"example.com/todoapp/todos"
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

func routes(todo todos.TodoCommands, configs ...any) *app.App {
	a := gowuwu.NewApp[app.App](append(configs, web.Config{Addr: ":8080"}, auth.Config{FindUser: findUser, Login: login})...)
	a.Use(ops.Log)
	a.Add(todo.Logout).Post("/logout").CLI()
	a.Add(todo.Sweep).Post("/sweep").Cron("@every 20ms")

	a.Command(auth.SessionCommands.SignIn).Post("/session").CLI()
	a.Command(auth.SessionCommands.Me).Get("/session").CLI()
	a.Use(addTodos(todo))
	a.Mount("POST /mcp", a.MCPHandler())
	return a
}

// addTodos is an extension too: the app can be split in as many as needed.
func addTodos(todo todos.TodoCommands) func(*app.App) {
	return func(a *app.App) {
		t := a.Branch().Path("/todos")
		t.Add(todo.List).Get("").CLI()
		t.Add(todo.Create).Post("").SignedIn().CLI()
		t.Add(todo.Export).Get("/export")
		t.Add(todo.Get).Get("/{id}").CLI().MCP(mcp.ReadOnly)
		t.Add(todo.Put).Put("/{id}")
		t.Add(todo.Archive).Post("/{id}/archive")
		t.Add(todo.Delete).Delete("/{id}").CLI()
	}
}

func main() { routes(todos.New()).Run() }

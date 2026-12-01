package main

import (
	"context"

	"example.com/todoapp/app"
	"example.com/todoapp/auth"
	"example.com/todoapp/todos"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

// findUser is fake: the token is the name. Never do it in a real app.
func findUser(_ context.Context, token string) (auth.User, error) {
	if token == "root" {
		return auth.User{Name: token, Role: "admin"}, nil
	}
	return auth.User{Name: token}, nil
}

// Queue gets a normal function, so it doesn't know gowuwu.
type Queue struct {
	Create func(context.Context, todos.NewTodo) (todos.Created, error)
}

func routes(a *app.App, todo *todos.Service) Queue {
	v1 := a.HTTP("/v1").WithLog().Branch()

	create := v1.HTTP("POST /todos").CLI("todo create").MCP("todo_create").
		Doc(gowuwu.Doc{Summary: "Create a todo"}).
		Command(todo.Create)
	v1.HTTP("GET /todos").CLI("todo list").MCP("todo_list").Command(todo.List)
	v1.HTTP("GET /todos/{id}").CLI("todo get").MCP("todo_get").Public().Command(todo.Get)
	v1.HTTP("POST /payments").CLI("pay").MCP("pay").Command(todos.Pay)
	v1.HTTP("GET /me").CLI("whoami").MCP("me").Command(auth.Me)

	// It doesn't ask for the user, but it needs a login and a role.
	admin := v1.HTTP("/admin").CLI("admin").MCP("admin").WithRole("admin").Branch()
	admin.HTTP("DELETE /todos").CLI("delete-all").MCP("delete_all").Command(todo.DeleteAll)

	return Queue{Create: create.Call}
}

func main() {
	a := app.New(auth.Config{FindUser: findUser},
		web.New(web.Config{Addr: ":8080", Title: "Todos", Version: "0.3"}),
		cli.New(cli.Config{}),
		mcp.New(mcp.Config{}),
	)
	routes(a, &todos.Service{})
	a.Run()
}

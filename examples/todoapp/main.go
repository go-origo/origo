// Command todoapp demonstrates a complete gowuwu v0.4 multi-channel application
// serving HTTP (with OpenAPI and mounted MCP), CLI, and stdio MCP from one command graph.
package main

import (
	"context"
	"fmt"
	"net/http"
	"os"

	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/core"
	"github.com/gowuwu/gowuwu/examples/todoapp/app"
	"github.com/gowuwu/gowuwu/examples/todoapp/auth"
	"github.com/gowuwu/gowuwu/examples/todoapp/todos"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

func findUser(_ context.Context, token string) (auth.User, error) {
	if token == "root" {
		return auth.User{Name: token, Role: "admin"}, nil
	}
	return auth.User{Name: token}, nil
}

// Queue demonstrates passing Create.Call to background workers without coupling to core.
type Queue struct {
	Create func(context.Context, todos.NewTodo) (todos.Created, error)
}

func routes(a *app.App, todo *todos.Service) Queue {
	v1 := a.HTTP("/v1").WithLog().Branch()

	create := v1.HTTP("POST /todos").CLI("todo create").MCP("todo_create").
		Doc(core.Doc{Summary: "Create a todo"}).
		Command(todo.Create)
	v1.HTTP("GET /todos").CLI("todo list").MCP("todo_list").Command(todo.List)
	v1.HTTP("GET /todos/export").CLI("todo export").MCP("todo_export").Public().Command(todo.Export)
	v1.HTTP("GET /todos/{id}").CLI("todo get").MCP("todo_get").Public().Command(todo.Get)
	v1.HTTP("POST /payments").CLI("pay").MCP("pay").Command(todos.Pay)
	v1.HTTP("POST /windows").CLI("window").MCP("window").Command(todos.ScheduleWindow)
	v1.HTTP("POST /session").Command(todos.IssueSession)
	v1.HTTP("GET /session").Public().Command(todos.ReadSession)
	v1.HTTP("GET /me").CLI("whoami").MCP("me").Command(auth.Me)

	v1.HTTP("POST /todos/clone").Command(func(ctx context.Context, in todos.NewTodo) (todos.Created, core.Err2[todos.NoCredit, todos.NameTaken]) {
		// Nested Command.Call runs with caller's auth user and ignores outer WithInput.
		out, err := create.Call(auth.WithUser(ctx, in.User), todos.NewTodo{Title: in.Title + "-copy"})
		return out, err
	})

	admin := v1.HTTP("/admin").CLI("admin").MCP("admin").WithRole("admin").Branch()
	admin.HTTP("DELETE /todos").CLI("delete-all").MCP("delete_all").Command(todo.DeleteAll)

	return Queue{Create: create.Call}
}

func main() {
	a := app.New(
		auth.Config{FindUser: findUser},
		web.New(web.Config{
			Addr:       ":8080",
			Title:      "Todos",
			Version:    "0.4.0",
			Docs:       &web.DocsConfig{},
			Middleware: []func(http.Handler) http.Handler{uiMiddleware},
		}),
		cli.New(cli.Config{}),
		mcp.New(mcp.Config{Path: "/mcp", Name: "todoapp", Version: "0.4.0"}),
	)
	routes(a, &todos.Service{})
	if err := a.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(core.ExitCode(err))
	}
}

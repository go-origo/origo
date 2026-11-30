package reports

import (
	"context"

	"example.com/todoapp/app"
	"example.com/todoapp/todos"
)

func Make(ctx context.Context, a *app.App, title string) (todos.Created, error) {
	return a.Call(ctx, todos.TodoCommands.Create, todos.NewTodo{Title: title})
}

package reports

import (
	"context"

	"example.com/todoapp/api"
	"example.com/todoapp/app"
)

func Make(ctx context.Context, a *app.App, title string) (api.Created, error) {
	return a.Call(ctx, api.TodoCommands.Create, api.NewTodo{Title: title})
}

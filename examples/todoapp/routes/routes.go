// Package routes registers the todoapp commands on every channel.
package routes

import (
	"context"
	"io"
	"net/http"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/examples/todoapp/app"
	"github.com/go-origo/origo/examples/todoapp/auth"
	"github.com/go-origo/origo/examples/todoapp/todos"
)

// Queue demonstrates passing Create.Call to background workers without coupling to core.
type Queue struct {
	Create func(context.Context, todos.NewTodo) (todos.Created, error)
}

func healthHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok\n")
	})
}

// Register registers every command of the app. The returned Queue lets background
// workers create todos through the same pipeline.
func Register(a *app.App, todo *todos.Service) Queue {
	a.Public().HTTP("GET /healthz").Handler(healthHandler())
	purge := a.Public().WithCronLog().CRON("@every 1h").
		Doc(core.Doc{Summary: "Purge expired todos"}).
		Command(todo.PurgeExpired)

	v1 := a.HTTP("/v1").WithLog().Branch()

	create := v1.HTTP("POST /todos").CLI("todo create").MCP("todo_create").WS("todo.create").
		Doc(core.Doc{Summary: "Create a todo"}).
		Command(todo.Create)
	v1.HTTP("GET /todos").CLI("todo list").MCP("todo_list").WS("todo.list").
		Doc(core.Doc{Summary: "List todos"}).
		Command(todo.List)
	v1.HTTP("GET /todos/summary").CLI("todo summary").MCP("todo_summary").WS("todo.summary").
		Doc(core.Doc{Summary: "Summarize todos", OperationID: "summarizeTodos"}).
		Public().
		Command(todo.Summarize)
	v1.HTTP("GET /todos/export").CLI("todo export").MCP("todo_export").
		Doc(core.Doc{Summary: "Export todos as CSV"}).
		Public().
		Command(todo.Export)
	v1.HTTP("GET /todos/stream").CLI("todo stream").
		Doc(core.Doc{Summary: "Stream every todo, one at a time"}).
		Public().
		Stream(todo.Stream)
	v1.HTTP("GET /todos/{id}").CLI("todo get").MCP("todo_get").WS("todo.get").
		Doc(core.Doc{Summary: "Get a todo by ID"}).
		Public().
		Command(todo.Get)
	v1.HTTP("DELETE /todos/{id}").CLI("todo delete").MCP("todo_delete").
		Doc(core.Doc{
			Summary:     "Delete a todo by ID",
			Description: "Prompts interactively on CLI unless --yes is passed.",
		}).
		Command(todo.Delete)
	v1.HTTP("POST /payments").CLI("pay").MCP("pay").
		Doc(core.Doc{Summary: "Submit a payment"}).
		Command(todos.Pay)
	v1.HTTP("POST /windows").CLI("window").MCP("window").
		Doc(core.Doc{Summary: "Schedule a time window"}).
		Command(todos.ScheduleWindow)
	v1.HTTP("POST /release").CLI("release check").MCP("release_check").
		Doc(core.Doc{Summary: "Validate release metadata"}).
		Command(todos.CheckRelease)
	v1.HTTP("GET /ops/status").CLI("ops status").MCP("ops_status").
		Doc(core.Doc{Summary: "Inspect runtime, cron, and lazy store status", OperationID: "getOpsStatus"}).
		Public().
		Command(todo.OpsStatus)
	v1.HTTP("POST /session").Command(todos.IssueSession)
	v1.HTTP("GET /session").Public().Command(todos.ReadSession)
	v1.HTTP("GET /me").CLI("whoami").MCP("me").
		Doc(core.Doc{Summary: "Show the current caller"}).
		Command(auth.Me)

	v1.HTTP("POST /todos/clone").Doc(core.Doc{OperationID: "cloneTodo"}).Command(func(ctx context.Context, in todos.NewTodo) (todos.Created, core.Err2[todos.NoCredit, todos.NameTaken]) {
		// Nested Command.Call runs with caller's auth user and ignores outer WithInput.
		out, err := create.Call(auth.WithUser(ctx, in.User), todos.NewTodo{Title: in.Title + "-copy"})
		return out, err
	})

	admin := v1.HTTP("/admin").CLI("admin").MCP("admin").WithRole("admin").Branch()
	admin.HTTP("DELETE /todos").CLI("delete-all", cli.Confirm("Delete all todos?")).MCP("delete_all").
		Doc(core.Doc{Summary: "Delete all todos"}).
		Command(todo.DeleteAll)
	admin.HTTP("POST /sweep").CLI("sweep").MCP("sweep").
		Doc(core.Doc{Summary: "Trigger the cron housekeeping job now", OperationID: "sweepTodos"}).
		Command(func(ctx context.Context, _ core.NoInput) (todos.SweepResult, core.NoErrors) {
			err := cron.Trigger(ctx, a, purge.Info())
			return todos.SweepResult{Sweeps: todo.SweepCount()}, err
		})

	return Queue{Create: create.Call}
}

// Command todoapp demonstrates a complete gowuwu v0.4 multi-channel application
// serving HTTP (with OpenAPI and mounted MCP), CLI, and stdio MCP from one command graph.
package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/core"
	"github.com/gowuwu/gowuwu/cron"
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

func healthHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok\n")
	})
}

func routes(a *app.App, todo *todos.Service) Queue {
	a.Decorate("build_info", todos.BuildInfo{Version: "0.4.0"})
	a.Public().HTTP("GET /healthz").Handler(healthHandler())
	a.Public().Cron("@every 1h").Command(todo.PurgeExpired)

	v1 := a.HTTP("/v1").WithLog().Branch()

	create := v1.HTTP("POST /todos").CLI("todo create").MCP("todo_create").
		Doc(core.Doc{Summary: "Create a todo"}).
		Command(todo.Create)
	v1.HTTP("GET /todos").CLI("todo list").MCP("todo_list").Command(todo.List)
	v1.HTTP("GET /todos/summary").CLI("todo summary").MCP("todo_summary").
		Doc(core.Doc{Summary: "Summarize todos", OperationID: "summarizeTodos"}).
		Public().
		Command(todo.Summarize)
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
	admin.Set(cli.Confirm, "Delete all todos?").HTTP("DELETE /todos").CLI("delete-all").MCP("delete_all").Command(todo.DeleteAll)

	return Queue{Create: create.Call}
}

func mcpResources(todo *todos.Service) []mcp.Resource {
	return []mcp.Resource{{
		URI:         "todo://summary",
		Name:        "Todo Summary",
		Description: "Live count of todos stored in todoapp.",
		MIMEType:    "application/json",
		Read: func(context.Context) ([]mcp.ResourceContent, error) {
			sum, _ := todo.Summarize(context.Background(), todos.SummaryInput{Build: todos.BuildInfo{Version: "0.4.0"}})
			return []mcp.ResourceContent{{
				URI:      "todo://summary",
				MIMEType: "application/json",
				Text:     fmt.Sprintf(`{"version":%q,"count":%d}`, sum.Version, sum.Count),
			}}, nil
		},
	}}
}

func mcpPrompts() []mcp.Prompt {
	return []mcp.Prompt{{
		Name:        "plan_todos",
		Description: "Suggest how to inspect and prioritize todos.",
		Arguments:   []mcp.PromptArgument{{Name: "focus", Description: "Optional focus area"}},
		Get: func(_ context.Context, args map[string]string) (*mcp.PromptResult, error) {
			focus := args["focus"]
			if focus == "" {
				focus = "all open items"
			}
			return &mcp.PromptResult{
				Description: "Prioritize todos",
				Messages: []mcp.PromptMessage{{
					Role:    "user",
					Content: mcp.PromptContent{Type: "text", Text: "Use todo_list and todo_summary to review " + focus + "."},
				}},
			}, nil
		},
	}}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(core.ExitCode(err))
	}
}

func run() error {
	audit := core.NewLazy(func(context.Context) (string, error) {
		return "audit-ready", nil
	}, nil)
	defer func() { _ = audit.Close() }()

	todo := &todos.Service{Audit: audit}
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
		mcp.New(mcp.Config{
			Path:      "/mcp",
			Name:      "todoapp",
			Version:   "0.4.0",
			Resources: mcpResources(todo),
			Prompts:   mcpPrompts(),
		}),
		cron.New(cron.Config{}),
	)
	routes(a, todo)
	return a.Run()
}

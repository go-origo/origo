// Command todoapp demonstrates a complete origo v0.4 multi-channel application
// serving HTTP (with OpenAPI and mounted MCP), CLI, and stdio MCP from one command graph.
package main

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/examples/todoapp/app"
	"github.com/go-origo/origo/examples/todoapp/auth"
	"github.com/go-origo/origo/examples/todoapp/todos"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

// DEMO ONLY: two fixed accounts whose tokens default to "ada" and "root" for local runs.
// Set TODOAPP_USER_TOKEN and TODOAPP_ADMIN_TOKEN to secrets anywhere else; production
// code verifies real credentials (sessions, signed tokens) instead.
var demoUsers = []struct {
	env, fallback string
	user          auth.User
}{
	{"TODOAPP_USER_TOKEN", "ada", auth.User{Name: "ada"}},
	{"TODOAPP_ADMIN_TOKEN", "root", auth.User{Name: "root", Role: "admin"}},
}

func findUser(_ context.Context, token string) (auth.User, error) {
	for _, d := range demoUsers {
		want := cmp.Or(os.Getenv(d.env), d.fallback)
		if subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1 {
			return d.user, nil
		}
	}
	return auth.User{}, auth.InvalidToken{}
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
	purge := a.Public().WithCronLog().Cron("@every 1h").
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

	v1.HTTP("POST /todos/clone").Command(func(ctx context.Context, in todos.NewTodo) (todos.Created, core.Err2[todos.NoCredit, todos.NameTaken]) {
		// Nested Command.Call runs with caller's auth user and ignores outer WithInput.
		out, err := create.Call(auth.WithUser(ctx, in.User), todos.NewTodo{Title: in.Title + "-copy"})
		return out, err
	})

	admin := v1.HTTP("/admin").CLI("admin").MCP("admin").WithRole("admin").Branch()
	admin.Set(cli.Confirm, "Delete all todos?").
		HTTP("DELETE /todos").CLI("delete-all").MCP("delete_all").
		Doc(core.Doc{Summary: "Delete all todos"}).
		Command(todo.DeleteAll)
	admin.HTTP("POST /sweep").CLI("sweep").MCP("sweep").
		Doc(core.Doc{Summary: "Trigger the cron housekeeping job now"}).
		Command(func(ctx context.Context, _ core.NoInput) (todos.SweepResult, core.NoErrors) {
			err := cron.Trigger(ctx, a, purge.Info())
			return todos.SweepResult{Sweeps: todo.SweepCount()}, err
		})

	return Queue{Create: create.Call}
}

func mcpResources(todo *todos.Service) []mcp.Resource {
	return []mcp.Resource{
		{
			URI:         "todo://summary",
			Name:        "Todo Summary",
			Description: "Live count of todos stored in todoapp.",
			MIMEType:    "application/json",
			Read: func(ctx context.Context) ([]mcp.ResourceContent, error) {
				sum, err := todo.Summarize(ctx, todos.SummaryInput{Build: todos.BuildInfo{Version: "0.4.0"}})
				if err != nil {
					return nil, err
				}
				return []mcp.ResourceContent{{
					URI:      "todo://summary",
					MIMEType: "application/json",
					Text:     fmt.Sprintf(`{"version":%q,"count":%d}`, sum.Version, sum.Count),
				}}, nil
			},
		},
		{
			URI:         "todo://status",
			Name:        "Runtime Status",
			Description: "Build metadata, store backend, sweep count, and lazy init state.",
			MIMEType:    "application/json",
			Read: func(ctx context.Context) ([]mcp.ResourceContent, error) {
				st, err := todo.OpsStatus(ctx, todos.OpsStatusInput{Build: todos.BuildInfo{Version: "0.4.0"}})
				if err != nil {
					return nil, err
				}
				raw, err := json.Marshal(st)
				if err != nil {
					return nil, err
				}
				return []mcp.ResourceContent{{
					URI:      "todo://status",
					MIMEType: "application/json",
					Text:     string(raw),
				}}, nil
			},
		},
	}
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

func resolveStorePath() string {
	switch v := os.Getenv("TODOAPP_DB"); v {
	case "":
		// A per-user directory: a file in the shared temp dir is readable or replaceable by others.
		if dir, err := os.UserCacheDir(); err == nil {
			return filepath.Join(dir, "origo-todoapp", "todos.json") // the save creates the directory
		}
		return filepath.Join(os.TempDir(), "origo-todoapp.json")
	case "memory":
		return ""
	default:
		return v
	}
}

func run() error {
	audit := core.NewLazy(func(context.Context) (string, error) {
		return "audit-ready", nil
	}, nil)
	defer func() { _ = audit.Close() }()

	addr := os.Getenv("TODOAPP_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080" // loopback only: the demo tokens default to "ada" and "root"
	}
	todo := &todos.Service{Audit: audit, StorePath: resolveStorePath()}
	a := app.New(
		auth.Config{FindUser: findUser},
		web.New(web.Config{
			Addr:       addr,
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
		ws.New(ws.Config{}),
	)
	routes(a, todo)
	return a.Run()
}

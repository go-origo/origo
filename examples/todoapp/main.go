package main

import (
	"fmt"

	"github.com/gowuwu/gowuwu/app"
	"github.com/gowuwu/gowuwu/authz"
	"github.com/gowuwu/gowuwu/channel"
	"github.com/gowuwu/gowuwu/effect"
	"github.com/gowuwu/gowuwu/observability"
	"github.com/gowuwu/gowuwu/openapi"
	"github.com/gowuwu/gowuwu/security"

	"github.com/gowuwu/gowuwu/examples/todoapp/internal/cachectl"
	"github.com/gowuwu/gowuwu/examples/todoapp/internal/cleanup"
)

func main() {
	newServer(loadConfig(), OpenDB()).Run()
}

func newServer(cfg Config, db *DB) *app.Server {
	todos := NewTodos(db)
	hooks := NewHooks(db, cfg.HookSecret, cfg.HookOrg)
	access := authz.New(authz.Config[User]{Roles: roles, Role: func(u User) string { return u.Role }})
	cl := cleanup.New(cleanup.Config{Days: 90, Store: db})

	s := app.New(
		app.WithHTTP(cfg.Addr),
		app.WithCLI(),
		app.WithMCP(channel.MCPConfig{Path: "/mcp", Secret: cfg.MCPSecret}),
		app.WithCron(),
		app.WithProblemBase("https://todo.example/problems/"),
	)

	s.Modules(
		observability.New(observability.Config{Addr: cfg.MetricsAddr, Ready: observability.Checks{"db": db.Ping}}),
		security.New(security.Config{CORS: security.CORS{Origins: cfg.Origins}}),
		openapi.New(openapi.Config{UI: "/docs"}),
		cachectl.New(cachectl.Config{MaxAge: 0}),
		access,
		cl,
	)
	s.Use(reqid, slowlog)

	g := s.Group("todos").Use(session, orgOf(db))

	r := g.Group("").Use(access.Need(TodosRead))
	r.Handle("list", todos.List).Get("").CLI().MCP().
		Doc(app.Doc{Summary: "List todos"})
	r.Handle("get", todos.Get).Get("/{id}").CLI().MCP().
		Doc(app.Doc{Summary: "Get a todo", Errors: []error{ErrNotFound}})

	w := g.Group("").Use(access.Need(TodosWrite))
	w.Handle("create", todos.Create).Post("").CLI().MCP().
		Doc(app.Doc{Summary: "Create a todo", Errors: []error{ErrTooMany}})
	w.Handle("quick", todos.QuickAdd).Post("/quick").
		Doc(app.Doc{Summary: "Create a todo from the HTML form", Errors: []error{ErrTooMany}})
	w.Handle("update", todos.Update).Patch("/{id}").CLI().MCP().
		Doc(app.Doc{Summary: "Update a todo", Errors: []error{ErrNotFound, ErrNotTheOwner}})
	w.Handle("delete", todos.Delete).Delete("/{id}").
		CLI(channel.Confirm(askDelete)).MCP(channel.Confirm(askDelete)).
		Doc(app.Doc{Summary: "Delete a todo", Errors: []error{ErrNotFound, ErrNotTheOwner}})

	a := g.Group("").Use(access.Need(TodosAdmin))
	a.Handle("export", todos.Export).Get("/export").CLI().
		Doc(app.Doc{Summary: "Export all todos of the org"})
	a.Handle("import", todos.Import).Post("/import").CLI().
		Doc(app.Doc{Summary: "Import todos from CSV", Errors: []error{ErrBadCSV, ErrTooMany}})

	s.Group("hooks").Handle("github", hooks.GitHub).Post("/github").
		Doc(app.Doc{Summary: "Receive GitHub issue events", Errors: []error{ErrBadSignature}})

	j := s.Group("jobs")
	j.Handle("remind", todos.Remind).Cron("0 8 * * *").
		Doc(app.Doc{Summary: "Remind owners of overdue todos", Effect: effect.Write})
	j.Handle("purge", cl.Purge).Cron("0 3 * * *").CLI(channel.Confirm(askPurge)).
		Doc(app.Doc{Summary: "Purge todos closed more than 90 days ago", Effect: effect.Destructive})

	return s
}

func askDelete(in DeleteTodo) string { return fmt.Sprintf("Delete todo %s?", in.ID) }

func askPurge(app.NoInput) string { return "Purge todos closed more than 90 days ago?" }

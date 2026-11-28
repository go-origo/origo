package main

import (
	"fmt"

	"github.com/gowuwu/contrib/observability"
	"github.com/gowuwu/contrib/openapi"
	"github.com/gowuwu/gowuwu/app"
	"github.com/gowuwu/gowuwu/authz"
	"github.com/gowuwu/gowuwu/channel"
	"github.com/gowuwu/gowuwu/effect"
	"github.com/gowuwu/gowuwu/security"

	"github.com/gowuwu/gowuwu/examples/todoapp/internal/cachectl"
	"github.com/gowuwu/gowuwu/examples/todoapp/internal/cleanup"
	"github.com/gowuwu/gowuwu/examples/todoapp/internal/status"
)

func main() {
	newServer(loadConfig(), OpenDB()).Run()
}

func newServer(cfg Config, db *DB) *app.Server {
	todos := NewTodos(db)
	hooks := NewHooks(db, cfg.HookSecret, cfg.HookOrg)
	cl := cleanup.New(cleanup.Config{Days: 90, Store: db})
	access := authz.New(authz.Config[User]{Roles: roles, Role: func(u User) string { return u.Role }})

	s := app.New("todoapp").
		HTTP(cfg.Addr).
		CLI().
		MCP(channel.MCPConfig{Path: "/mcp", Secret: cfg.MCPSecret}).
		Cron().
		ProblemBase("https://todo.example/problems/")

	s.Modules(
		observability.New(observability.Config{Addr: cfg.MetricsAddr, Ready: observability.Checks{"db": db.Ping}}),
		openapi.New(openapi.Config{UI: "/docs"}),
		status.New("1.0.0"),
	)
	s.Use(
		security.Headers(security.Config{CORS: security.CORS{Origins: cfg.Origins}}),
		reqid,
		slowlog,
	)

	g := s.Group("todos").Use(
		security.RateLimit(security.Rate{PerMinute: 120}),
		cachectl.NoStore(),
		session,
		orgOf(db),
	)

	r := g.With(access.Need(TodosRead))
	app.Get(r, "list", "", todos.List).CLI().MCP().
		Doc(app.Doc{Summary: "List todos"})
	app.Get(r, "get", "/{id}", todos.Get).CLI().MCP().
		Doc(app.Doc{Summary: "Get a todo", Errors: []error{ErrNotFound}})

	w := g.With(access.Need(TodosWrite))
	app.Post(w, "create", "", todos.Create).CLI().MCP().
		Doc(app.Doc{Summary: "Create a todo", Errors: []error{ErrTooMany}})
	app.Post(w, "quick", "/quick", todos.QuickAdd).
		Doc(app.Doc{Summary: "Create a todo from the HTML form", Errors: []error{ErrTooMany}})
	app.Patch(w, "update", "/{id}", todos.Update).CLI().MCP().
		Doc(app.Doc{Summary: "Update a todo", Errors: []error{ErrNotFound, ErrNotTheOwner}})
	app.HandleVoid(w, "delete", todos.Delete).Delete("/{id}").
		CLI(channel.Confirm(askDelete)).MCP(channel.Confirm(askDelete)).
		Doc(app.Doc{Summary: "Delete a todo", Errors: []error{ErrNotFound, ErrNotTheOwner}})

	a := g.With(access.Need(TodosAdmin))
	app.HandleStream(a, "export", todos.Export).Get("/export").CLI().
		Doc(app.Doc{Summary: "Export all todos of the org"})
	app.Post(a, "import", "/import", todos.Import).MaxBody(10 << 20).CLI().
		Doc(app.Doc{Summary: "Import todos from CSV", Errors: []error{ErrBadCSV, ErrTooMany}})

	app.HandleVoid(s.Group("hooks"), "github", hooks.GitHub).Post("/github").
		Doc(app.Doc{Summary: "Receive GitHub issue events", Errors: []error{ErrBadSignature, ErrBadPayload, ErrOrgSuspended, ErrTooMany}})

	j := s.Group("jobs")
	app.HandleVoid(j, "remind", todos.Remind).Cron("0 8 * * *").
		Doc(app.Doc{Summary: "Remind owners of overdue todos", Effect: effect.Write})
	app.Handle(j, "purge", cl.Purge).Cron("0 3 * * *").CLI(channel.Confirm(askPurge)).
		Doc(app.Doc{Summary: "Purge todos closed more than 90 days ago", Effect: effect.Destructive})

	return s
}

func askDelete(in DeleteTodo) string { return fmt.Sprintf("Delete todo %s?", in.ID) }

func askPurge(app.NoInput) string { return "Purge todos closed more than 90 days ago?" }

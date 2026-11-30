// The gowuwu playground: a todo app with real state, on HTTP, CLI, MCP and cron.
//
//	go run .                     # server on :8080 (or $PORT), cron and the inbox
//	go run . --help              # the CLI
//	go run . mcp                 # MCP on stdio
package main

import (
	"context"
	"embed"
	"net/http"
	"os"
	"slices"

	"example.com/playground/app"
	"example.com/playground/auth"
	"example.com/playground/health"
	"example.com/playground/ops"
	"example.com/playground/store"
	"example.com/playground/teams"
	"example.com/playground/todos"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

// page is the playground in a browser, on GET /. docs is Swagger UI, on GET /docs.
var (
	//go:embed index.html
	page []byte
	//go:embed docs.html
	docs []byte
	// source is this module's code, so the page can show what runs at each step.
	//go:embed *.go app auth health ops store teams todos
	source embed.FS
)

func html(b []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(b)
	})
}

// users are fixed: the token is the name, so curl stays short.
var users = map[string]struct {
	password string
	teams    []string
}{
	"ada": {"ada-pass", []string{"core"}},
	"bob": {"bob-pass", []string{"ops", "core"}},
	"eve": {"eve-pass", nil},
}

func findUser(_ context.Context, token string) (auth.User, error) {
	u, ok := users[token]
	if !ok {
		return auth.User{}, auth.SignInFirst{}
	}
	return auth.User{Name: token, Teams: slices.Clone(u.teams)}, nil
}

func login(_ context.Context, name, password string) (string, error) {
	if u, ok := users[name]; !ok || u.password != password {
		return "", auth.WrongPassword{}
	}
	return name, nil
}

type options struct {
	db    string // the JSON file
	addr  string // empty: $PORT or :8080
	inbox string // a folder of queue messages; empty: no queue
	sweep string // how often cron sweeps the archived todos
}

func newApp(o options) *app.App {
	db := &store.Store{Path: o.db}
	a := gowuwu.NewApp[app.App](
		web.Config{Addr: o.addr, Title: "gowuwu playground", Version: "0.2"},
		auth.Config{FindUser: findUser, Login: login},
	)
	a.Use(ops.Log)
	a.Init(func(context.Context) (func(context.Context) error, error) {
		return nil, db.Open() // not with --help, so help works without the file
	})

	// auth added these commands: the app only chooses their channels.
	a.Command(auth.SessionCommands.SignIn).Post("/session").CLI()
	a.Command(auth.SessionCommands.Me).Get("/session").CLI().MCP(mcp.ReadOnly)
	a.Command(auth.SessionCommands.Logout).Post("/logout").CLI()

	a.Use(addTodos(todos.New(db), o.sweep))
	a.Use(addTeams(teams.New(db)))
	a.Use(ops.Reasons) // after or before the channels: Exposed gives the same answer
	a.Use(health.Check)
	a.Handle("GET /{$}", html(page))
	a.Handle("GET /docs", html(docs))
	a.Handle("GET /source/", http.StripPrefix("/source/", http.FileServerFS(source)))
	a.Mount("POST /mcp", a.MCPHandler())
	if o.inbox != "" {
		a.Use(inbox(o.inbox))
	}
	return a
}

// addTodos is an extension too: the app is split in as many as needed.
func addTodos(todo todos.TodoCommands, sweep string) func(*app.App) {
	return func(a *app.App) {
		t := a.Branch().Path("/todos")
		t.Add(todo.List).Get("").CLI().MCP(mcp.ReadOnly).Doc("list the todos, 5 per page")
		t.Add(todo.Export).Get("/export").Doc("all the todos as CSV")
		t.Add(todo.Get).Get("/{id}").CLI().MCP(mcp.ReadOnly)

		w := t.Branch().SignedIn() // from here down, a token is needed
		w.Add(todo.Create).Post("").CLI().MCP()
		w.Add(todo.Put).Put("/{id}").CLI()
		w.Add(todo.Archive).Post("/{id}/archive").CLI().MCP()
		w.Add(todo.Delete).Delete("/{id}").CLI()

		// No HTTP: cron has no token, and an admin can run it from the CLI.
		a.Add(todo.Sweep).CLI().Cron(sweep).Doc("delete the archived todos")
	}
}

func addTeams(team teams.TeamCommands) func(*app.App) {
	return func(a *app.App) {
		b := a.Branch().Path("/teams/{team}").SignedIn().Wrap(teams.Member, teams.NotAMember{})
		b.Add(team.Todos).Get("/todos").CLI()
	}
}

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func main() {
	newApp(options{
		db:    env("PLAYGROUND_DB", "playground.json"),
		inbox: env("PLAYGROUND_INBOX", "inbox"),
		sweep: env("PLAYGROUND_SWEEP", "@every 1m"),
	}).Run()
}

package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"example.com/auth"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

func TestMistakes(t *testing.T) {
	todos := &Todos{OpenDB()}
	for _, c := range []struct {
		name string
		f    func(a *App)
		want string
	}{
		{"nil", func(a *App) { a.Add((func(*gowuwu.Ctx[none]) (string, error))(nil)) }, "the command is nil"},
		{"no config", func(a *App) { a.Add(todos.List) }, "needs auth.Config{FindUser: ...}"},
		{"cli on mcp's name", func(a *App) { a.Add(todos.List).Name("mcp").CLI().MCP() }, "starts the MCP server"},
		{"expose from Ready", func(a *App) {
			a.Ready(func(c []*gowuwu.Command) (err error) {
				defer func() { err = fmt.Errorf("%v", recover()) }()
				c[0].Expose("x", "y")
				return
			}).Add(todos.List)
		}, "every command is final now"},
		{"no field, no input", func(a *App) { a.Add(todos.Cleanup).Get("/a/{id}") }, "but the command's input has no field for it"},
		{"route on a group", func(a *App) { a.Group().Get("/x").Add(todos.List) }, "Get must be called on a command, after Add"},
		{"two routes", func(a *App) { a.Add(todos.List).Get("/a").Post("/b") }, "Post can't be used here, because Get already sets it"},
		{"path on a command", func(a *App) { a.Add(todos.List).Path("/a").Get("/b") }, "Path works on the app or on a group"},
		{"no slash", func(a *App) { a.Add(todos.List).Get("todos") }, `must start with /`},
		{"status without a route", func(a *App) { a.Add(todos.List).Status(201) }, "Status needs a route"},
		{"same route", func(a *App) { a.Add(todos.List).Get("/a"); a.Add(todos.Export).Get("/a") }, "is already used at"},
		{"conflicting routes", func(a *App) { a.Add(todos.Get).Get("/a/{id}/x"); a.Add(todos.Delete).Get("/a/b/{id}") }, "conflicts with"},
		{"id moves", func(a *App) { a.Add(todos.Get).Get("/a/{id}"); a.Add(todos.Delete).Delete("/a") }, "use another input type"},
		{"no field", func(a *App) { a.Add(todos.List).Get("/a/{id}") }, "has no field for it"},
		{"mount on a command", func(a *App) { a.Add(todos.List).Mount("/x", http.NotFoundHandler()) }, "Mount works on the app or on a group"},
		{"mount twice", func(a *App) { a.Mount("/x", http.NotFoundHandler()).Mount("/x", http.NotFoundHandler()) }, "conflicts with"},
		{"cron on a group", func(a *App) { a.Group().Cron("0 3 * * *") }, "Cron must be called on a command"},
		{"cron input", func(a *App) { a.Add(todos.Create).Cron("0 3 * * *") }, "nothing can fill the required input"},
		{"mcp stream", func(a *App) { a.Add(todos.Export).MCP() }, "remove .MCP()"}, {"cli on a group", func(a *App) { a.Group().CLI() }, "CLI must be called on a command"},
		{"raw on cron", func(a *App) { a.Handle("GET /x", http.NotFoundHandler()).Cron("0 3 * * *") }, "can only run on http, but it is also connected to cron"},
		{"chained add", func(a *App) { a.Add(todos.List).Add(todos.Export) }, "use the app or a group instead"},
		{"anonymous", func(a *App) { a.Add(func(c *gowuwu.Ctx[none]) (string, error) { return "", nil }) }, "has no name"},
		{"same name", func(a *App) { a.Add(todos.List); a.Add(todos.List) }, "both called"},
		{"unknown name", func(a *App) { a.Add(todos.List); a.Command("todos.lst").MCP(mcp.ReadOnly) }, `no command is called "todos.lst"`},
	} {
		app := gowuwu.NewApp[App](auth.Config{FindUser: todos.db.FindUser})
		if c.name == "no config" {
			app = gowuwu.NewApp[App]()
		}
		c.f(app)
		err := app.Build()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		} else {
			t.Log(c.name, "=>", err)
		}
	}
}

// An auth rule written once works for every caller.
func TestAuthFromEverywhere(t *testing.T) {
	todos := &Todos{OpenDB()}
	app := gowuwu.NewApp[App](auth.Config{FindUser: todos.db.FindUser})
	app.SignedIn()
	app.Add(todos.Cleanup).Post("/clean").CLI().MCP()
	app.Handle("POST /mcp", app.MCPHandler())
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.Call(t.Context(), todos.Cleanup, nil); err != auth.ErrSignIn {
		t.Error(err)
	}
	if _, err := app.Call(auth.WithUser(t.Context(), auth.User{Name: "cron"}), todos.Cleanup, nil); err != nil {
		t.Error(err)
	}
	req(t, h, 401, "Unauthorized", "POST", "/clean", "")
	req(t, h, 204, "", "POST", "/clean", "", "Authorization", "ada")
	req(t, h, 401, "", "POST", "/mcp", `{"method":"tools/list"}`) // the tool list is protected too
	req(t, h, 200, "todos_cleanup", "POST", "/mcp", `{"method":"tools/list"}`, "Authorization", "ada")
	if err := app.Exec(t.Context(), "todos", "cleanup"); err == nil || err.Error() != "sign in first" {
		t.Error(err)
	}
}

func TestExactPath(t *testing.T) {
	app := web.New()
	app.Path("/api").Add(version).Get("/")
	app.Handle("/files/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(r.URL.Path)) }))
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	req(t, h, 200, "1.2", "GET", "/api/", "")
	req(t, h, 404, "", "GET", "/api/other", "")
	req(t, h, 200, "/api/files/x", "GET", "/api/files/x", "")
	req(t, h, 200, "openapi", "GET", "/api/openapi.json", "")
}

func TestAbort(t *testing.T) {
	app := web.New()
	app.Handle("GET /abort", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) }))
	app.Handle("GET /panic", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { panic("secret") }))
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	req(t, h, 500, "internal error", "GET", "/panic", "")
	defer func() {
		if recover() != http.ErrAbortHandler {
			t.Error("lost the abort")
		}
	}()
	h.ServeHTTP(newRecorder(), newGet("/abort"))
}

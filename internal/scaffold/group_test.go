package scaffold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The generators register on the group of the app's HTTP routes, and their tests, which
// have no group, use the whole path.
func TestGroup(t *testing.T) {
	const written = "api := a.HTTP(\"/api\").Branch()\n"
	for name, c := range map[string]struct {
		with          []string
		group         string // in place of the one origo new writes
		channels      []string
		bind, testing string
	}{
		"new app":          {bind: `api.HTTP("POST /todos/archive").CLI(`, testing: `a.HTTP("POST /api/todos/archive").CLI(`},
		"another prefix":   {group: "api := a.Timeout(5).HTTP(\"/v2\").Branch()\n", bind: `api.HTTP("POST /todos/archive").CLI(`, testing: `a.HTTP("POST /v2/todos/archive").CLI(`},
		"older app":        {group: "api := a\n", bind: `	a.HTTP("POST /todos/archive").CLI(`, testing: `a.HTTP("POST /todos/archive").CLI(`},
		"not on HTTP":      {channels: []string{"cli"}, bind: `	a.CLI("todos archive")`, testing: `a.CLI("todos archive")`},
		"app without HTTP": {with: []string{"cli"}, channels: []string{"http", "cli"}, bind: `	a.HTTP("POST /todos/archive").CLI(`, testing: `a.HTTP("POST /todos/archive").CLI(`},
	} {
		t.Run(name, func(t *testing.T) {
			dir, m := newApp(t, c.with...)
			routes := readFile(t, dir, "routes/routes.go")
			if has := strings.Contains(routes, written); has != (c.with == nil) {
				t.Fatalf("routes.go has the group: %v\n%s", has, routes)
			}
			if c.group != "" {
				routes = strings.Replace(routes, written, c.group, 1)
				if err := os.WriteFile(filepath.Join(dir, "routes", "routes.go"), []byte(routes), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			p, err := NewCommand(m, MakeCommand{Ref: "todos.Archive", With: c.channels})
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Register(dir); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(p.Next, c.bind) || !strings.Contains(string(p.Edits[0].After), c.bind) {
				t.Errorf("no %s in\n%s\n%s", c.bind, p.Next, p.Edits[0].After)
			}
			if body := string(p.Files[1].Body); !strings.Contains(body, c.testing) {
				t.Errorf("no %s in\n%s", c.testing, body)
			}
			if err := p.Write(dir); err != nil {
				t.Fatal(err)
			}
			// make:test and make:middleware follow the same routes.
			if err := os.Remove(filepath.Join(dir, "todos", "archive_test.go")); err != nil {
				t.Fatal(err)
			}
			if p, err = NewTest(m, MakeTest{Ref: "todos.Archive", Channels: c.channels}); err != nil {
				t.Fatal(err)
			}
			if body := string(p.Files[0].Body); !strings.Contains(body, c.testing) {
				t.Errorf("make:test: no %s in\n%s", c.testing, body)
			}
		})
	}

	_, m := newApp(t)
	p, err := NewMiddleware(m, MakeMiddleware{Ref: "auth.RequireAdmin"})
	if err != nil || !strings.Contains(p.Next, `	api.With(auth.RequireAdmin).HTTP("POST /todos")`) || strings.Contains(p.Next, "%!") {
		t.Errorf("make:middleware: %v\n%s", err, p.Next)
	}
}

// In an app with auth, which refuses a command that does not say who may call it, the
// generators write WithAuth.
func TestGeneratedAuth(t *testing.T) {
	const written = "api := a.HTTP(\"/api\").Branch()\n"
	for name, c := range map[string]struct {
		group, bind, note string
		channels          []string
	}{
		// The command line has no logged-in user, so it is bound only on request.
		"default":        {bind: `	api.WithAuth().HTTP("POST /todos/archive").` + "\n", note: "is left out: --with=http,cli binds it too."},
		"with cli":       {channels: []string{"http", "cli"}, bind: `	api.WithAuth().HTTP("POST /todos/archive").CLI("todos archive").`, note: "so the command line, which has none, is refused"},
		"only cli":       {channels: []string{"cli"}, bind: `	a.CLI("todos archive").`},
		"without HTTP":   {channels: []string{"mcp"}, bind: `	a.WithAuth().MCP("todos_archive").`, note: "WithAuth() lets"},
		"declared group": {group: "api := a.Public().HTTP(\"/api\").Branch()\n", bind: `	api.HTTP("POST /todos/archive").`, note: "The command line, which has no logged-in user, is left out"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, m := newAppFrom(t, Project{Name: "demo", Module: "example.com/demo", Replace: repoRoot(t), Now: addNow})
			if c.group != "" {
				rewrite(t, dir, "routes/routes.go", written, c.group)
			}
			p, err := NewCommand(m, MakeCommand{Ref: "todos.Archive", With: c.channels})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(p.Next, c.bind) {
				t.Errorf("no %s in\n%s", c.bind, p.Next)
			}
			if !strings.Contains(p.After, c.note) || c.note == "" && p.After != "" {
				t.Errorf("After = %q, want %q", p.After, c.note)
			}
			if body := string(p.Files[1].Body); strings.Contains(body, "WithAuth") {
				t.Errorf("the test, which has no auth, uses WithAuth:\n%s", body)
			}
		})
	}
}

package compile

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const head = `package x

import (
	"context"

	"example.com/auth"
	"example.com/lang"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/web"
)

type App struct {
	gowuwu.App[App]
	web.Routes[App]
	auth.Auth[App]
}

type Ctx[In any] = gowuwu.AppCtx[App, In]
type Small struct{ gowuwu.App[Small] }
type New struct{ Title string }
type Other struct{ Title string }
type Todo struct{ ID int }
type Todos struct{}

func (t *Todos) Create(c *Ctx[New]) (Todo, error)                      { return Todo{}, nil }
func (t *Todos) Clean(c *gowuwu.Ctx[gowuwu.NoInput]) (gowuwu.NoOutput, error) { return nil, nil }

var ctx = context.Background()
var app = gowuwu.NewApp[App]()
var todos = new(Todos)
var _ = lang.Of
`

// Every line must fail to compile, with this message. The ones that start with "ok" compile.
func TestCompileErrors(t *testing.T) {
	dir, err := os.MkdirTemp(".", "tmp")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	for _, x := range [][2]string{
		{`func _() { todo, err := app.Call(ctx, todos.Create, New{"x"}); var _ Todo = todo; _ = err }`, "ok"},
		{`func _() { _, err := app.Call(ctx, todos.Clean, nil); _ = err }`, "ok"},
		{`func _() { app.Call(ctx, todos.Create, Other{"x"}) }`, "does not match inferred type New for I"},
		{`func _() { app.Call(ctx, todos.Create, nil) }`, "cannot use nil as New value"},
		{`func _() { app.Call(ctx, todos.Create) }`, "not enough arguments in call to app.Call"},
		{`func _() { app.Call(ctx, todos.Clean, New{}) }`, "does not match inferred type"},
		{`func _() { var s string; s, _ = app.Call(ctx, todos.Create, New{}); _ = s }`, "as string value in"},
		{`func _() { app.Call(ctx, todos.Creat, New{}) }`, "todos.Creat undefined"},
		{`func _() { app.Call(ctx, func(int) {}, 1) }`, "cannot infer"},
		{`func _() { app.Call(todos.Create, New{}) }`, "not enough arguments"},
		{`func f(c *Ctx[New]) { c.Call(ctx, todos.Create, New{}) }`, "c.Call undefined"},
		{`func f(c *Ctx[New]) { c.Ext().Call(ctx, todos.Create, New{}) }`, "cannot call pointer method Call on App"},
		{`func f(c *Ctx[New]) { _ = c.Ext().MustUser().Name }`, "ok"},
		{`func f(c *Ctx[New]) { u := c.Ext().User(); _ = u }`, "assignment mismatch"},
		{`func f(c *Ctx[New]) { c.Ext().SignedIn() }`, "cannot call pointer method SignedIn on App"},
		{`func f(c *Ctx[New]) { c.Ext().Status(201) }`, "cannot call pointer method Status on App"},
		{`func f(c *Ctx[New]) { x := c.Ext(); x.Status(201) }`, "ok"},
		{`func f(c *Ctx[New]) { c.Ext().Lang() }`, "c.Ext().Lang undefined"},
		{`func f(c *gowuwu.AppCtx[Small, New]) { c.Ext().MustUser() }`, "c.Ext().MustUser undefined"},
		{`func f(c *gowuwu.Ctx[New]) { c.Ext().MustUser() }`, "c.Ext().MustUser undefined (type gowuwu.NoApp has no field or method MustUser)"},
		{`func f(c *gowuwu.Ctx[New]) { auth.MustUser(c) }`, "ok"},
		{`func f(c *gowuwu.AppCtx[New, App]) {}`, "New does not satisfy gowuwu.AnyApp"},
		{`func f(c *Ctx[New]) { c.MustUser() }`, "c.MustUser undefined"},
		{`func _() { app.Group().Add(todos.Create).Post("/x").SignedIn() }`, "ok"},
		{`func _() { gowuwu.NewApp[Small]().Add(todos.Clean).Post("/x") }`, ".Post undefined"},
	} {
		if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte(head+x[0]+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("go", "build", "./"+dir).CombinedOutput()
		_, text, _ := strings.Cut(strings.TrimSpace(string(out)), "x.go:")
		text = strings.ReplaceAll(text, "\n", " | ")
		if (x[1] == "ok") != (err == nil) || !strings.Contains(text, x[1]) && x[1] != "ok" {
			t.Errorf("%s\n  %s", x[0], out)
		}
		t.Logf("%-95s %s", x[0], text)
	}
}

// The wrong layout: server declares App and Ctx and imports todos, which imports server.
func TestCycle(t *testing.T) {
	out, err := exec.Command("go", "build", "cycle/server").CombinedOutput()
	t.Logf("%s", out)
	if err == nil || !strings.Contains(string(out), "import cycle not allowed") {
		t.Error(err)
	}
}

// The core knows no network, and channels use only its public API.
func TestDependencies(t *testing.T) {
	for _, p := range []string{"github.com/gowuwu/gowuwu", "github.com/gowuwu/gowuwu/cli", "github.com/gowuwu/gowuwu/cron", "example.com/auth", "example.com/topic", "layouts/split/notes"} {
		out, err := exec.Command("go", "list", "-deps", p).Output()
		if err != nil {
			t.Fatal(err)
		}
		for d := range strings.Lines(string(out)) {
			if d = strings.TrimSpace(d); d == "net" || strings.HasPrefix(d, "net/") {
				t.Error(p, "uses", d)
			}
		}
	}
	for _, p := range []string{"github.com/gowuwu/gowuwu/web", "github.com/gowuwu/gowuwu/cli", "github.com/gowuwu/gowuwu/mcp", "github.com/gowuwu/gowuwu/cron", "example.com/trpc", "example.com/topic", "example.com/auth"} {
		out, err := exec.Command("go", "list", "-f", `{{join .Imports "\n"}}`, p).Output()
		if err != nil || strings.Contains(string(out), "unsafe") || strings.Contains(string(out), "internal/") {
			t.Error(p, string(out), err)
		}
		src, err := exec.Command("go", "list", "-f", `{{range .GoFiles}}{{$.Dir}}/{{.}} {{end}}`, p).Output()
		for _, f := range strings.Fields(string(src)) {
			b, err := os.ReadFile(f)
			if err != nil || strings.Contains(string(b), "go:linkname") {
				t.Error(f, err)
			}
		}
		if err != nil {
			t.Error(err)
		}
	}
}

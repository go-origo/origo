package compile

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const head2 = `package x

import (
	"context"

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/web"
)

var _ = context.Background
var _ = web.New

type Phones[S any] struct{ gowuwu.Ext[S] }

func (p Phones[S]) Call() string { return "ring" }

type Titles[S any] struct{ gowuwu.Ext[S] }

func (t Titles[S]) Name() string { return "title" }
func (t Titles[S]) In() string { return "in" }
func (t Titles[S]) Err() error { return nil }

type none = gowuwu.NoInput
`

func TestSkClashes(t *testing.T) {
	dir, err := os.MkdirTemp(".", "tmp")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	for _, x := range [][2]string{
		{`type App struct { gowuwu.App[App]; Phones[App] }
func f(c *gowuwu.AppCtx[App, none]) (string, error) { return c.Ext().Call(), nil }`, "ambiguous selector c.Ext().Call"},
		{`type App struct { gowuwu.App[App]; Phones[App] }
func f(c *gowuwu.AppCtx[App, none]) (string, error) { return c.Ext().Phones.Call(), nil }
func g(a *App) { a.App.Call(context.Background(), f, nil) }`, "ok"},
		{`type App struct { gowuwu.App[App]; Titles[App] }
func f(a *App, cmd func(*gowuwu.Ctx[none]) (string, error)) { a.Add(cmd).Name("x") }`, "ambiguous selector a.Add(cmd).Name"},
		{`type App struct { gowuwu.App[App]; Titles[App] }
func (a *App) Name(s string) *App { return a.App.Name(s) }
func f(a *App, cmd func(*gowuwu.Ctx[none]) (string, error)) { a.Add(cmd).Name("x") }
func g(c *gowuwu.AppCtx[App, none]) (string, error) { return c.Ext().Titles.Name() + c.Ext().In(), c.Err() }`, "ok"},
		{`type App struct { gowuwu.App[App]; web.Routes[App] }
func f(c *gowuwu.AppCtx[App, none]) (string, error) { return "", c.Ext().Build() }`, "cannot call pointer method Build"},
		{`type App struct { gowuwu.App[App]; web.Routes[App] }
func f(c *gowuwu.AppCtx[App, none]) (string, error) { return "", c.Ext().App.Build() }`, "cannot call pointer method Build"},
	} {
		if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte(head2+x[0]+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("go", "build", "./"+dir).CombinedOutput()
		_, text, _ := strings.Cut(strings.TrimSpace(string(out)), "x.go:")
		if (x[1] == "ok") != (err == nil) || x[1] != "ok" && !strings.Contains(text, x[1]) {
			t.Errorf("%s\n  %s", x[0], out)
		}
		t.Logf("%s\n   -> %s", x[0], text)
	}
}

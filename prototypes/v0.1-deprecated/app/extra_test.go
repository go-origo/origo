package main

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/web"
)

// A handler for one command keeps everything that is above the command.
func TestPartKeepsRules(t *testing.T) {
	hits := 0
	app := web.New()
	app.Middleware(func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++; h.ServeHTTP(w, r) })
	})
	one := app.Group().Wrap(deny).Path("/x").Group().Add(version).Get("/v")
	h, err := one.Handler()
	if err != nil {
		t.Fatal(err)
	}
	req(t, h, 403, "denied", "GET", "/x/v", "")
	if hits != 1 {
		t.Error(hits)
	}
}

// What other channels know about a command doesn't depend on its HTTP route.
func TestSchemaIgnoresHTTP(t *testing.T) {
	todos := &Todos{OpenDB()}
	var got []string
	for _, route := range []bool{false, true} {
		app := empty()
		cmd := app.Add(todos.Get)
		if route {
			cmd.Get("/todos/{id}")
		}
		if err := app.Build(); err != nil {
			t.Fatal(err)
		}
		b, _ := gowuwu.JSON(app.Commands()[0].Schema()["required"])
		got = append(got, string(b))
	}
	t.Log("required:", got)
	if got[0] != got[1] {
		t.Error(got)
	}
}

func TestIdleIsLogged(t *testing.T) {
	var out strings.Builder
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	defer slog.SetDefault(old)
	app := gowuwu.New()
	app.Add(version).Each(func(c *gowuwu.Command) error { c.Expose("x", "x"); return nil })
	app.Add(hello)
	app.Start(func(context.Context, []*gowuwu.Command) error { return nil })
	if err := app.Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Log(out.String())
	if !strings.Contains(out.String(), "commands=[hello]") {
		t.Error(out.String())
	}
}

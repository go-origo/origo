package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.com/todoapp/auth"
	"example.com/todoapp/topic"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/cron"
	"github.com/gowuwu/gowuwu/web"
)

func req(t *testing.T, h http.Handler, want int, part, method, path, body string, head ...string) {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i < len(head); i += 2 {
		r.Header.Set(head[i], head[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != want || !strings.Contains(w.Body.String()+w.Header().Get("Content-Type"), part) {
		t.Errorf("%s %s: %d %s, want %d %q", method, path, w.Code, w.Body, want, part)
	}
}

func TestApp(t *testing.T) {
	db := OpenDB()
	todos := &Todos{db}
	app := newApp(db, todos)
	if _, err := app.Call(t.Context(), todos.List, ListTodos{}); err == nil || !strings.Contains(err.Error(), "Build") {
		t.Error(err)
	}
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	ada := []string{"Authorization", "ada"}
	req(t, h, 201, `"title":"Milk","by":"ada"`, "POST", "/todos", `{"title":" Milk "}`, ada...)
	req(t, h, 401, "problem+json", "POST", "/todos", `{"title":`)
	req(t, h, 400, `"field":"title"`, "POST", "/todos", `{}`, ada...)
	req(t, h, 400, "reserved", "POST", "/todos", `{"title":" inbox "}`, ada...)
	req(t, h, 400, "not a known field", "POST", "/todos", `{"title":"x","by":"root"}`, ada...)
	req(t, h, 200, "2", "POST", "/todos/import", `{"titles":["a","b"]}`, ada...)
	req(t, h, 200, "}\n{", "GET", "/todos/export", "")
	req(t, h, 200, "Oat", "PUT", "/todos/1", `{"title":"Oat","done":true}`)
	req(t, h, 404, "todo not found", "GET", "/todos/99", "")
	req(t, h, 200, "todos_update", "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	for _, part := range []string{"todos.create", "maxLength", `"201"`, `"401"`, "sign in first", "todo not found"} {
		req(t, h, 200, part, "GET", "/openapi.json", "")
	}
	ctx := auth.WithUser(t.Context(), auth.User{Name: "bob"})
	if todo, err := app.Call(ctx, todos.Create, NewTodo{Title: " Tea "}); err != nil || todo.Title != "Tea" || todo.By != "bob" {
		t.Error(todo, err)
	}
	if _, err := app.Call(t.Context(), todos.Create, NewTodo{Title: "x"}); err != auth.ErrSignIn {
		t.Error(err)
	}
	if todo, err := gowuwu.Test(ctx, todos.Create, NewTodo{Title: "Milk"}); err != nil || todo.By != "bob" {
		t.Error(todo, err)
	}
	if _, err := app.Call(t.Context(), todos.Cleanup, nil); err != nil {
		t.Error(err)
	}
	items, err := app.Call(t.Context(), todos.Export, nil)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, err := range items {
		if err != nil {
			t.Error(err)
		}
		n++
	}
	if n == 0 {
		t.Error("no items")
	}
}

func TestCLI(t *testing.T) {
	for _, args := range []string{"--meta Authorization=ada todos create --title Milk", "todos update --id 1 --title Milk", "todos update 1 Milk"} {
		var out bytes.Buffer
		cli.Out = &out
		db := OpenDB()
		if err := newApp(db, &Todos{db}).Exec(t.Context(), strings.Fields(args)...); err != nil || !strings.Contains(out.String(), `"Milk"`) {
			t.Error(args, err, out.String())
		}
	}
}

type Small struct {
	gowuwu.App[Small]
	web.Routes[Small]
	cli.CommandLine[Small]
	cron.Jobs[Small]
}

type Jobs struct{ app *Small }

func (j *Jobs) Reindex(c *gowuwu.Ctx[gowuwu.NoInput]) (string, error) { return c.Channel(), nil }
func (j *Jobs) Cleanup(c *gowuwu.Ctx[gowuwu.NoInput]) (string, error) {
	return j.app.Call(c, j.Reindex, nil) // not allowed
}

// Sections 2, 5 and 7: no channel, a late connection, two groups, no calls between commands.
func TestRules(t *testing.T) {
	app := gowuwu.NewApp[Small]()
	j := &Jobs{app}
	order := ""
	mark := func(s string) gowuwu.Wrapper {
		return func(c *gowuwu.Call, next gowuwu.Next) error { order += s; return next(c) }
	}
	app.Add(j.Reindex)
	app.Add(j.Cleanup).Cron("0 3 * * *", "0 15 * * *")
	app.Command("jobs.reindex").CLI()
	admin, public := app.Group(), app.Group()
	admin.Wrap(mark("2"))
	shared := &Jobs{app}
	admin.Add(shared.Reindex).Name("admin.reindex")
	public.Add(shared.Reindex).Name("public.reindex")
	app.Wrap(mark("1"))
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Call(t.Context(), j.Cleanup, nil); err == nil || !strings.Contains(err.Error(), "commands can't call commands") {
		t.Error(err)
	}
	if _, err := app.Call(t.Context(), shared.Reindex, nil); err == nil {
		t.Error("ambiguous call")
	} else {
		t.Log(err)
	}
	order = ""
	if _, err := admin.Call(t.Context(), shared.Reindex, nil); err != nil || order != "12" {
		t.Error(order, err)
	}
	if _, err := app.Call(t.Context(), j.Reindex, nil); err != nil {
		t.Error(err)
	}
	got := ""
	for _, c := range app.Commands() {
		got += c.Name + ":"
		for _, ch := range []string{"http", "cli", "cron"} {
			if _, ok := c.Exposed(ch); ok {
				got += " " + ch
			}
		}
		got += "\n"
	}
	if got != "jobs.reindex: cli\njobs.cleanup: cron\nadmin.reindex:\npublic.reindex:\n" {
		t.Error(got)
	}
}

type Events struct {
	gowuwu.App[Events]
	topic.Topics[Events]
	auth.Auth[Events]
}

type broker chan func([]byte) error

func (b broker) Subscribe(_ context.Context, _ string, f func([]byte) error) { b <- f }

func note(c *gowuwu.Ctx[NewTodo]) (string, error) { got <- c.In.Title; return "", nil }

var got = make(chan string, 1)

func TestTopic(t *testing.T) {
	b := make(broker, 1)
	find := OpenDB().FindUser
	app := gowuwu.NewApp[Events](topic.Config{Broker: b}, auth.Config{FindUser: find})
	app.Add(note).Topic("todos.new")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- app.Exec(ctx) }()
	select {
	case send := <-b:
		if err := send([]byte(`{"title":" x "}`)); err != nil || <-got != "x" {
			t.Error(err)
		}
		if err := send([]byte(`{}`)); err == nil {
			t.Error("not validated")
		}
	case err := <-done:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("not subscribed")
	}
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
	err := gowuwu.NewApp[Events]().Build()
	if err == nil || !strings.Contains(err.Error(), "needs topic.Config") || !strings.Contains(err.Error(), "needs auth.Config") {
		t.Error(err)
	}
	t.Log(err)
	bad := gowuwu.NewApp[Events](topic.Config{Broker: b}, auth.Config{FindUser: find})
	bad.Add(note).Topic("same")
	bad.Add(note).Name("note2").Topic("same")
	if err := bad.Build(); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Error(err)
	}
}

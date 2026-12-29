package main

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/examples/todoapp/app"
	"github.com/go-origo/origo/examples/todoapp/auth"
	"github.com/go-origo/origo/examples/todoapp/config"
	"github.com/go-origo/origo/examples/todoapp/routes"
	"github.com/go-origo/origo/examples/todoapp/todos"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

func TestCLIAndMCP(t *testing.T) {
	x := newTestApp(t, func(a *app.App) {
		routes.Register(a, &todos.Service{})
	})
	has(t, x.cli("--help"), "todo create --title ... [--authorization] Create a todo", "admin delete-all", "[--trace-id]")
	has(t, x.cli("help"), "todo list")
	group := x.cli("todo", "--help")
	has(t, group, "todo create", "todo list")
	hasNot(t, group, "pay", "admin")
	hasNot(t, x.cli("todo", "create", "-h"), "todo list")
	has(t, x.cli("nope", "--help"), "unknown command")
	has(t, x.cli("todo", "create", "--title=--help", "--authorization=ada"), `"title": "--help"`)
	has(t, x.cli("todo", "create"), "sign in first")
	has(t, x.cli("todo", "create", "--authorization=ada"), "title: is required")
	has(t, x.cli("todo", "create", "--title"), "needs a value", "usage:")
	has(t, x.cli("todo", "get", "1"), `"title": "--help"`)
	has(t, x.cli("todo", "list", "--trace-id=t1"), `"trace": "t1"`)
	has(t, x.cli("pay", "10.50", "--authorization=ada"), `"amount": "10.50"`)
	has(t, x.cli("pay", "0.00", "--authorization=ada"), "more than 0.00")

	h, _ := mcp.Handler(x)
	list := serve(h, "POST", "/", "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`).Body.String()
	has(t, list, `"name":"admin_delete_all"`, `"amount":{"type":"string","example":"10.50"}`, `"maxLength":100`, `"trace"`)
	hasNot(t, list, "ser\":", "oken", "uthorization")
	has(t, serve(h, "POST", "/", "", `{bad`).Body.String(), "-32700")
	has(t, serve(h, "POST", "/", "", `{"jsonrpc":"2.0","id":1,"method":"x"}`).Body.String(), "-32601")
}

func TestMCPStops(t *testing.T) {
	in, keepOpen := io.Pipe()
	defer func() { _ = keepOpen.Close() }()
	a, err := newApp(auth.Config{FindUser: config.FindUser}, origo.Config{
		Channels: []core.Channel{
			web.New(web.Config{}),
			cli.New(cli.Config{Out: io.Discard}),
			mcp.New(mcp.Config{In: in, Out: io.Discard}),
			cron.New(cron.Config{}),
			ws.New(ws.Config{}),
		},
	}, func(a *app.App) {
		routes.Register(a, &todos.Service{})
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Exec(ctx, "mcp") }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("it is still waiting for stdin")
	}
}

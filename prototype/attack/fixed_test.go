package attack

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/topic"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/cron"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

func must(t *testing.T, ok bool, args ...any) {
	t.Helper()
	if !ok {
		t.Error(args...)
	}
}

func TestFixed(t *testing.T) {
	// early calls, also from an extension and from a goroutine in a hook
	ran := 0
	cmd := func(c *gowuwu.Ctx[ID]) (gowuwu.NoOutput, error) { ran++; return nil, nil }
	app := gowuwu.New()
	call := func() error { _, err := app.Call(context.Background(), cmd, ID{1}); return err }
	app.Use(func(g *gowuwu.Group) {
		g.Add(cmd).Name("f")
		must(t, call() != nil, "an extension ran it")
	})
	app.Ready(func([]*gowuwu.Command) error {
		res := make(chan error, 1)
		go func() { res <- call() }()
		return <-res
	})
	app.Wrap(deny)
	done := make(chan error, 1)
	go func() { done <- app.Build() }()
	select {
	case err := <-done:
		t.Log(err)
		must(t, err != nil && ran == 0, err, ran)
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock")
	}

	// Build inside Build returns an error
	app = gowuwu.New()
	app.Each(func(*gowuwu.Command) error { return app.Build() })
	app.Add(cmd).Name("f")
	err := app.Build()
	must(t, err != nil, err)

	// public fields don't change how a command runs
	note := func(c *gowuwu.Ctx[Note]) (string, error) { return "ran", nil }
	app = gowuwu.New()
	app.Add(note).Name("note")
	must(t, app.Build() == nil)
	c := app.Commands()[0]
	c.Fields, c.Errors, c.In, c.Out, c.Stream, c.Name = nil, nil, nil, nil, true, "x"
	got, err := app.Call(t.Context(), note, Note{})
	must(t, got == "" && err != nil && strings.Contains(err.Error(), "is required"), got, err)
	got, err = app.Call(t.Context(), note, Note{"x"})
	must(t, got == "ran" && err == nil, got, err)

	// Expose twice, and raw handlers on another channel
	app = gowuwu.New()
	app.Add(cmd).Name("f")
	app.Each(func(c *gowuwu.Command) error { c.Expose("q", "one"); c.Expose("q", "two"); return nil })
	err = app.Build()
	t.Log(err)
	must(t, err != nil)
	a := gowuwu.NewApp[All]()
	a.Handle("GET /x", http.NotFoundHandler()).Topic("events").Cron("0 3 * * *")
	err = a.Build()
	t.Log(err)
	must(t, err != nil && strings.Contains(err.Error(), "connected to topic") && strings.Contains(err.Error(), "connected to cron"))

	// nothing on a group
	a = gowuwu.NewApp[All]()
	a.CLI()
	a.Group().MCP()
	err = a.Build()
	t.Log(err)
	must(t, err != nil && strings.Contains(err.Error(), "CLI must be") && strings.Contains(err.Error(), "MCP must be"))
}

// Calls while the app is being set up, in another goroutine.
func TestSetupRace(t *testing.T) {
	for range 1000 {
		ran := false
		cmd := func(c *gowuwu.Ctx[none]) (gowuwu.NoOutput, error) { ran = true; return nil, nil }
		app := gowuwu.New()
		app.Add(cmd).Name("f")
		done := make(chan struct{})
		go func() { _, _ = app.Call(context.Background(), cmd, nil); close(done) }()
		app.Wrap(deny)
		_ = app.Build()
		<-done
		must(t, !ran, "a rule was lost")
	}
}

// The input is read once, even if many goroutines need it, and a cycle with a value is an error.
func TestInput(t *testing.T) {
	reads := 0
	var v *gowuwu.Value[int]
	v = gowuwu.NewValue(func(c *gowuwu.Call) (int, error) {
		in, err := c.Input()
		if err != nil {
			return 0, err
		}
		return len(in.(*Counted).Text), nil
	})
	cmd := func(c *gowuwu.Ctx[Counted]) (int, error) { return v.Get(c) }
	app := gowuwu.New()
	app.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() { _, _ = v.Get(c); _, _ = c.Input() })
		}
		wg.Wait()
		return next(c)
	})
	app.Add(cmd).Name("cmd")
	must(t, app.Build() == nil)
	n, err := app.Call(t.Context(), cmd, Counted{"abc", func(context.Context) error { reads++; return nil }})
	must(t, n == 3 && err == nil && reads == 1, n, err, reads)
	_, err = app.Call(t.Context(), cmd, Counted{"abc", func(ctx context.Context) error { _, err := v.Get(ctx); return err }})
	t.Log(err)
	must(t, err != nil && strings.Contains(err.Error(), "needs itself"), err)
}

type Counted struct {
	Text string
	F    func(context.Context) error `json:"-"`
}

func (c *Counted) InTransform(ctx context.Context) error { return c.F(ctx) }

type none = gowuwu.NoInput
type ID struct{ ID int }
type Note struct {
	Text string `validate:"required"`
}
type All struct {
	gowuwu.App[All]
	web.Routes[All]
	cli.CommandLine[All]
	mcp.Tools[All]
	cron.Jobs[All]
	topic.Topics[All]
}

var errDeny = gowuwu.Forbidden("denied")

func deny(c *gowuwu.Call, next gowuwu.Next) error { return errDeny }

func get(h http.Handler, m, p, body string) (int, string) {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(m, p, strings.NewReader(body)))
	return w.Code, w.Body.String()
}

// A whole group on the command line is a three-line extension, with the public API.
func onCLI(g *gowuwu.Group) {
	g.Each(func(cmd *gowuwu.Command) error { cmd.Expose("cli", cmd.Name); return nil })
}

func TestGroupOnCLI(t *testing.T) {
	var out strings.Builder
	old := cli.Out
	cli.Out = &out
	defer func() { cli.Out = old }()
	app := gowuwu.NewApp[All]()
	g := app.Group()
	g.Use(onCLI)
	g.Add(func(c *gowuwu.Ctx[ID]) (string, error) { return fmt.Sprint("got ", c.In.ID), nil }).Name("x")
	app.Add(func(c *gowuwu.Ctx[ID]) (string, error) { return "", nil }).Name("hidden")
	must(t, app.Exec(t.Context(), "x", "7") == nil)
	must(t, strings.Contains(out.String(), "got 7"), out.String())
	err := app.Exec(t.Context(), "hidden", "7")
	must(t, err != nil && strings.Contains(err.Error(), "unknown arguments"), err)
}

// A required ID, when a command is also a tool.
type NeedID struct {
	ID int `validate:"required"`
}

func TestNeedID(t *testing.T) {
	app := gowuwu.NewApp[All]()
	app.Add(func(c *gowuwu.Ctx[NeedID]) (string, error) { return "ran", nil }).Name("del").Delete("/x/{id}").CLI().MCP()
	app.Handle("POST /mcp", app.MCPHandler())
	h, err := app.Handler()
	must(t, err == nil, err)
	_, b := get(h, "POST", "/mcp", `{"id":1,"method":"tools/call","params":{"name":"del","arguments":{}}}`)
	t.Log(b)
	must(t, strings.Contains(b, "id is required"), b)
	err = app.Exec(t.Context(), "del")
	must(t, err != nil && strings.Contains(err.Error(), "id is required"), err)
}

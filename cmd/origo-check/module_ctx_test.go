package main

import (
	"context"
	"strings"
	"testing"
)

const moduleCtxModule = `package counter

import (
	"context"

	o "github.com/go-origo/origo"
)

type Config struct{ Start int }

var module = o.Register(o.Module[Config, Config]{
	Name:  "counter",
	Start: func(c Config) (Config, error) { return c, nil },
})

func Next(ctx context.Context) (int, error) {
	c, err := module.From(ctx)
	return c.Start, err
}

type Counter struct{}

func (Counter) Peek(ctx context.Context, n int) int { return n }
`

const moduleCtxPlain = `package plain

import (
	"context"

	"github.com/go-origo/origo"
)

// Like origo/grpc: the module adds a channel and reads nothing from ctx.
var module = origo.Register(origo.Module[struct{ Addr string }, int]{
	Name:  "plain",
	Start: func(struct{ Addr string }) (int, error) { return 0, nil },
})

func Run(ctx context.Context) error { _ = module; return ctx.Err() }
`

const moduleCtxApp = `package app

import (
	"context"

	"example.com/testapp/counter"
	"example.com/testapp/plain"
)

func use(ctx context.Context) {
	_, _ = counter.Next(context.Background())
	_, _ = counter.Next(context.TODO())
	_ = counter.Counter{}.Peek(context.Background(), 1)
	_, _ = counter.Next(ctx)
	_, _ = counter.Next(context.WithoutCancel(ctx))
	_ = plain.Run(context.Background())
	_, _ = counter.Next(context.Background()) //origo:ignore ctx
}
`

func TestBackgroundToModuleCalls(t *testing.T) {
	t.Parallel()
	dir := setupTempModule(t, map[string]string{
		"counter/counter.go": moduleCtxModule,
		"plain/plain.go":     moduleCtxPlain,
		"app/app.go":         moduleCtxApp,
	})
	diags, err := analyze(context.Background(), dir, "./app/...")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range diags {
		got = append(got, d.String())
	}
	want := []string{
		"app/app.go:11: passes context.Background() to counter.Next, which reads its module from ctx and fails outside a command: pass the command's ctx",
		"app/app.go:12: passes context.TODO() to counter.Next, which reads its module from ctx and fails outside a command: pass the command's ctx",
		"app/app.go:13: passes context.Background() to counter.Peek, which reads its module from ctx and fails outside a command: pass the command's ctx",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("diagnostics:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

package core_test

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
)

type benchmarkInput struct {
	Name  string        `json:"name" validate:"required,min=3,max=64"`
	Delay time.Duration `json:"delay" validate:"gte=10ms,lte=1m"`
	Prior int           `json:"priority" validate:"gte=1,lte=5"`
}

type benchmarkOutput struct {
	Name  string        `json:"name"`
	Delay time.Duration `json:"delay"`
	Prior int           `json:"priority"`
}

func benchmarkJob(_ context.Context, in benchmarkInput) (benchmarkOutput, core.NoErrors) {
	return benchmarkOutput{in.Name, 2 * in.Delay, in.Prior}, nil
}

func quietBenchmark(b *testing.B) {
	b.Helper()
	b.ReportAllocs()
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	b.Cleanup(func() { slog.SetDefault(logger) })
}

func buildBenchmark(b *testing.B, app *core.App) {
	b.Helper()
	if err := app.Build(); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkBuild(b *testing.B) {
	quietBenchmark(b)
	for b.Loop() {
		app := core.New(core.App{}, web.New(web.Config{}), cli.New(cli.Config{Out: io.Discard}), mcp.New(mcp.Config{Path: "/mcp"}))
		jobs := app.HTTP("/api").CLI("jobs").MCP("jobs").Branch()
		jobs.HTTP("POST /jobs").CLI("create").MCP("create").Command(benchmarkJob)
		jobs.HTTP("POST /jobs/preview").CLI("preview").MCP("preview").Command(benchmarkJob)
		jobs.HTTP("GET /status").CLI("status").MCP("status").Command(compileVersion)
		buildBenchmark(b, app)
	}
}

func BenchmarkCommandCall_NoInput(b *testing.B) {
	quietBenchmark(b)
	app := core.New(core.App{})
	cmd := app.Command(compileVersion)
	buildBenchmark(b, app)
	ctx := b.Context()
	for b.Loop() {
		if got, err := cmd.Call(ctx, core.NoInput{}); err != nil || got != "v0.4" {
			b.Fatalf("Call = %q, %v", got, err)
		}
	}
}

func BenchmarkCommandCall_InputAndValidate(b *testing.B) {
	quietBenchmark(b)
	app := core.New(core.App{})
	cmd := app.Command(benchmarkJob)
	buildBenchmark(b, app)
	ctx := b.Context()
	in := benchmarkInput{Name: "nightly", Delay: 250 * time.Millisecond, Prior: 3}
	for b.Loop() {
		if got, err := cmd.Call(ctx, in); err != nil || got.Delay != 500*time.Millisecond {
			b.Fatalf("Call = %+v, %v", got, err)
		}
	}
}

func BenchmarkCommandCall_MiddlewareChain(b *testing.B) {
	quietBenchmark(b)
	type counterKey struct{}
	count := func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		n, _ := ctx.Value(counterKey{}).(int)
		return next(context.WithValue(ctx, counterKey{}, n+1))
	}
	app := core.New(core.App{})
	cmd := app.With(count).With(count).With(count).
		Command(func(ctx context.Context, _ core.NoInput) (int, core.NoErrors) {
			return ctx.Value(counterKey{}).(int), nil
		})
	buildBenchmark(b, app)
	ctx := b.Context()
	for b.Loop() {
		if got, err := cmd.Call(ctx, core.NoInput{}); err != nil || got != 3 {
			b.Fatalf("Call = %d, %v", got, err)
		}
	}
}

func BenchmarkCommandCall_FiveHooks(b *testing.B) {
	type counterKey struct{}
	count := func(ctx context.Context, _ core.NoInput) (context.Context, core.NoErrors) {
		n, _ := ctx.Value(counterKey{}).(int)
		return context.WithValue(ctx, counterKey{}, n+1), nil
	}
	wrap := func(ctx context.Context, in core.NoInput, next core.Next) core.NoErrors {
		ctx, _ = count(ctx, in)
		return next(ctx)
	}
	for _, name := range []string{"With", "Before", "Mixed"} {
		b.Run(name, func(b *testing.B) {
			quietBenchmark(b)
			app := core.New(core.App{})
			var chain *core.App
			switch name {
			case "With":
				chain = app.With(wrap).With(wrap).With(wrap).With(wrap).With(wrap)
			case "Before":
				chain = app.Before(count).Before(count).Before(count).Before(count).Before(count)
			case "Mixed":
				chain = app.With(wrap).Before(count).Before(count).With(wrap).Before(count)
			}
			cmd := chain.Command(func(ctx context.Context, _ core.NoInput) (int, core.NoErrors) {
				return ctx.Value(counterKey{}).(int), nil
			})
			buildBenchmark(b, app)
			ctx := b.Context()
			for b.Loop() {
				if got, err := cmd.Call(ctx, core.NoInput{}); err != nil || got != 5 {
					b.Fatalf("Call = %d, %v", got, err)
				}
			}
		})
	}
}

func BenchmarkCommandCall_Resolver(b *testing.B) {
	quietBenchmark(b)
	type token struct {
		Value string `json:"token" validate:"required"`
	}
	type user string
	type userInput struct {
		User user `ext:"user"`
	}
	app := core.New(core.App{})
	app.Resolver("user", func(_ context.Context, in token) (user, core.NoErrors) {
		return user(strings.TrimPrefix(in.Value, "Bearer ")), nil
	})
	cmd := app.With(func(ctx context.Context, in userInput, next core.Next) core.Err[benchmarkMissing] {
		if in.User == "" {
			return benchmarkMissing{}
		}
		return next(ctx)
	}).Command(func(_ context.Context, in userInput) (string, core.NoErrors) { return string(in.User), nil })
	buildBenchmark(b, app)
	ctx := core.WithInput(b.Context(), token{Value: "Bearer ada"})
	for b.Loop() {
		if got, err := cmd.Call(ctx, userInput{}); err != nil || got != "ada" {
			b.Fatalf("Call = %q, %v", got, err)
		}
	}
}

type benchmarkMissing struct {
	core.NotFound[benchmarkMissing]
}

func BenchmarkInputBinding_JSON(b *testing.B) {
	quietBenchmark(b)
	app := core.New(core.App{}, web.New(web.Config{}))
	cmd := app.HTTP("POST /jobs").Command(benchmarkJob)
	buildBenchmark(b, app)
	view, ok := cmd.Info().For("http")
	if !ok {
		b.Fatal("command has no HTTP input plan")
	}
	set := core.NewFieldSet(view.Fields)
	data := []byte(`{"name":"nightly","delay":"250ms","priority":3}`)
	ctx := b.Context()
	for b.Loop() {
		read, err := core.ReadJSONSet(channel.Key{}, data, set)
		if err != nil {
			b.Fatal(err)
		}
		got, err := cmd.Info().Run(channel.Key{}, ctx, "http", channel.Request{Read: read})
		if err != nil {
			b.Fatal(err)
		}
		if got.(benchmarkOutput).Delay != 500*time.Millisecond {
			b.Fatalf("decoded command result = %+v", got)
		}
	}
}

func BenchmarkValidation(b *testing.B) {
	quietBenchmark(b)
	type contact struct {
		Name  string `json:"name" validate:"required,alpha,min=2,max=32"`
		Email string `json:"email" validate:"required,email"`
	}
	type input struct {
		Contacts []contact     `json:"contacts" validate:"gte=1,lte=10"`
		Mode     string        `json:"mode" validate:"oneof=immediate scheduled"`
		Interval time.Duration `json:"interval" validate:"gte=1s,lte=1h"`
	}
	app := core.New(core.App{})
	cmd := app.Command(func(context.Context, input) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	})
	buildBenchmark(b, app)
	ctx := b.Context()
	in := input{
		Contacts: []contact{{Name: "Ada", Email: "ada@example.org"}, {Name: "Grace", Email: "grace@example.org"}},
		Mode:     "scheduled", Interval: 15 * time.Second,
	}
	for b.Loop() {
		if _, err := cmd.Call(ctx, in); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkJSON_EncodeDecode(b *testing.B) {
	quietBenchmark(b)
	type payload struct {
		Job    benchmarkOutput `json:"job"`
		Labels []string        `json:"labels"`
	}
	in := payload{benchmarkOutput{"nightly", 250 * time.Millisecond, 3}, []string{"batch", "scheduled"}}
	for b.Loop() {
		data, err := channel.MarshalJSON(in)
		if err != nil {
			b.Fatal(err)
		}
		var out payload
		if err := channel.UnmarshalJSON(data, &out); err != nil || out.Job != in.Job {
			b.Fatalf("round trip = %+v, %v", out, err)
		}
	}
}

func BenchmarkMiddlewareFrames(b *testing.B) {
	pass := func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		return next(ctx)
	}
	for _, n := range []int{1, 2, 4, 6, 9} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			quietBenchmark(b)
			app := core.New(core.App{})
			chain := app
			for range n {
				chain = chain.With(pass)
			}
			cmd := chain.Command(compileVersion)
			buildBenchmark(b, app)
			ctx := b.Context()
			for b.Loop() {
				if got, err := cmd.Call(ctx, core.NoInput{}); err != nil || got != "v0.4" {
					b.Fatalf("Call = %q, %v", got, err)
				}
			}
		})
	}
}

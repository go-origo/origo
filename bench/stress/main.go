// Command stress runs a stateless origo HTTP and Streamable HTTP MCP server
// for load and stress benchmarking with tools such as oha.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
)

type stressApp struct {
	core.Core[stressApp]
}

type jobIDIn struct {
	ID string `json:"id"`
}

type jobGetIn struct {
	ID    string `json:"id"`
	Limit int    `json:"limit" http:"query=limit"`
}

type jobPage struct {
	ID    string `json:"id"`
	Limit int    `json:"limit"`
}

type jobCreateIn struct {
	Name     string        `json:"name" validate:"required,min=3,max=64"`
	Delay    time.Duration `json:"delay" validate:"gte=10ms,lte=1m"`
	Priority int           `json:"priority" validate:"gte=1,lte=5"`
}

type jobMissing struct {
	core.NotFound[jobMissing]
	ID string `json:"id"`
}

type item struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type largePayload struct {
	Items []item `json:"items"`
}

type listIn struct {
	N int `json:"n" http:"query=n" validate:"gte=1,lte=1000"`
}

type middlewareDepth struct{}

func ping(context.Context, core.NoInput) (bool, core.NoErrors) { return true, nil }

func countDepth(ctx context.Context, _ core.NoInput) (context.Context, core.NoErrors) {
	depth, _ := ctx.Value(middlewareDepth{}).(int)
	return context.WithValue(ctx, middlewareDepth{}, depth+1), nil
}

func newStressApp(addr string, onReady func(string)) *stressApp {
	app := core.New(channel.Key{}, stressApp{},
		web.New(web.Config{
			Addr:                  addr,
			Title:                 "Origo Stress",
			Version:               "0.4.0",
			DisableStartupMessage: true,
			OnReady:               onReady,
		}),
		mcp.New(mcp.Config{
			Path:    "/mcp",
			Name:    "origo-stress",
			Version: "0.4.0",
		}),
	)
	app.HTTP("GET /ping").Command(ping)
	app.HTTP("POST /echo/large").Command(func(_ context.Context, in largePayload) (largePayload, core.NoErrors) {
		return in, nil
	})
	app.HTTP("GET /list").Command(func(_ context.Context, in listIn) ([]item, core.NoErrors) {
		items := make([]item, in.N)
		for i := range items {
			items[i] = item{ID: i, Name: "benchmark item"}
		}
		return items, nil
	})
	app.Resolver("job", func(_ context.Context, in jobIDIn) (string, core.NoErrors) {
		return strings.ToUpper(in.ID), nil
	})
	app.HTTP("GET /mw/{id}").Before(countDepth).Before(countDepth).Before(countDepth).Before(countDepth).Before(countDepth).
		Command(func(ctx context.Context, in struct {
			Job string `ext:"job"`
		}) (struct {
			Job   string `json:"job"`
			Depth int    `json:"depth"`
		}, core.NoErrors) {
			depth, _ := ctx.Value(middlewareDepth{}).(int)
			return struct {
				Job   string `json:"job"`
				Depth int    `json:"depth"`
			}{in.Job, depth}, nil
		})
	app.HTTP("GET /jobs/{id}").Command(func(_ context.Context, in jobGetIn) (jobPage, core.NoErrors) {
		return jobPage(in), nil
	})
	app.HTTP("POST /jobs").Command(func(_ context.Context, in jobCreateIn) (jobCreateIn, core.NoErrors) {
		return in, nil
	})
	app.HTTP("GET /errors/{id}").Command(func(_ context.Context, in jobIDIn) (core.NoOutput, core.Err[jobMissing]) {
		return core.NoOutput{}, jobMissing{ID: in.ID}
	})
	app.MCP("job_create").Command(func(_ context.Context, in jobCreateIn) (jobCreateIn, core.NoErrors) {
		return in, nil
	})
	return app
}

func run() error {
	addr := flag.String("addr", "127.0.0.1:0", "HTTP listen address")
	metricsAddr := flag.String("metrics-addr", "", "optional separate metrics listen address")
	quiet := flag.Bool("quiet", true, "discard default slog output")
	flag.Parse()

	if *quiet {
		slog.SetDefault(slog.New(slog.DiscardHandler))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)

	var boundMetrics string
	if *metricsAddr != "" {
		server, listener, err := listenMetrics(ctx, *metricsAddr)
		if err != nil {
			return err
		}
		defer func() { _ = server.Close() }()
		boundMetrics = listener.Addr().String()
	}
	app := newStressApp(*addr, func(bound string) {
		_, _ = fmt.Println(bound)
		if boundMetrics != "" {
			_, _ = fmt.Println(boundMetrics)
		}
	})
	err := app.Exec(ctx)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func main() {
	if err := run(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "stress server:", err)
		os.Exit(1)
	}
}

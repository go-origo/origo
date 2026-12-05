// Command stress runs a stateless gowuwu HTTP and Streamable HTTP MCP server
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
	"syscall"
	"time"

	"github.com/gowuwu/gowuwu/core"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

type stressApp struct {
	core.Core[stressApp]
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

func newStressApp(addr string, onReady func(string)) *stressApp {
	app := core.New(
		stressApp{},
		web.New(web.Config{
			Addr:                  addr,
			Title:                 "gowuwu Stress",
			Version:               "0.4.0",
			DisableStartupMessage: true,
			OnReady:               onReady,
		}),
		mcp.New(mcp.Config{
			Path:    "/mcp",
			Name:    "gowuwu-stress",
			Version: "0.4.0",
		}),
	)
	app.HTTP("GET /jobs/{id}").Command(func(_ context.Context, in jobGetIn) (jobPage, core.NoErrors) {
		return jobPage(in), nil
	})
	app.HTTP("POST /jobs").Command(func(_ context.Context, in jobCreateIn) (jobCreateIn, core.NoErrors) {
		return in, nil
	})
	app.HTTP("GET /errors/{id}").Command(func(_ context.Context, in jobGetIn) (core.NoOutput, core.Err[jobMissing]) {
		return core.NoOutput{}, jobMissing{ID: in.ID}
	})
	app.MCP("job_create").Command(func(_ context.Context, in jobCreateIn) (jobCreateIn, core.NoErrors) {
		return in, nil
	})
	return app
}

func run() error {
	addr := flag.String("addr", "127.0.0.1:0", "HTTP listen address")
	quiet := flag.Bool("quiet", true, "discard default slog output")
	flag.Parse()

	if *quiet {
		slog.SetDefault(slog.New(slog.DiscardHandler))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)

	app := newStressApp(*addr, func(bound string) {
		_, _ = fmt.Println(bound)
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

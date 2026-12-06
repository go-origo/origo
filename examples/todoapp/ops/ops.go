// Package ops provides logging and rate-limiting middleware helpers for App.
package ops

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/origo-go/origo/core"
)

// Ops adds .WithLog(), .WithLimit(), and .WithOps() to App chains.
type Ops[S any] struct{ core.Ext[S] }

// TooManyCalls is returned when the configured call limit is exceeded.
type TooManyCalls struct {
	core.Limited[TooManyCalls]
	RetryAfter int `http:"header=Retry-After"`
	Max        int `json:"max"`
}

func logMiddleware(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
	call := core.Current(ctx)
	core.SetResponseHeader(ctx, "X-Command", call.Command.String())
	core.AddResponseHeader(ctx, "X-Channel", call.Channel)
	err := next(ctx)
	slog.Info("call", "command", call.Command.String(), "channel", call.Channel, "err", err)
	return err
}

func cronLogMiddleware(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
	call := core.Current(ctx)
	err := next(ctx)
	slog.Info("cron", "schedule", call.Command.Address("cron"), "err", err)
	return err
}

// limitWindow is how long maxCalls lasts before the count starts again.
const limitWindow = time.Minute

func limitMiddleware(maxCalls int) func(context.Context, core.NoInput, core.Next) core.Err[TooManyCalls] {
	var (
		mu    sync.Mutex
		calls int
		start time.Time
	)
	return func(ctx context.Context, _ core.NoInput, next core.Next) core.Err[TooManyCalls] {
		mu.Lock()
		if now := time.Now(); now.Sub(start) >= limitWindow {
			start, calls = now, 0
		}
		calls++
		over := calls > maxCalls
		mu.Unlock()
		if over {
			return TooManyCalls{RetryAfter: int(limitWindow.Seconds()), Max: maxCalls}
		}
		return next(ctx)
	}
}

// WithLog adds structured command call logging middleware.
func (o *Ops[S]) WithLog() *S { return o.With(logMiddleware) }

// WithCronLog adds cron-scoped execution logging middleware.
func (o *Ops[S]) WithCronLog() *S { return o.WithCron(cronLogMiddleware) }

// WithLimit allows maxCalls calls per minute.
func (o *Ops[S]) WithLimit(maxCalls int) *S { return o.With(limitMiddleware(maxCalls)) }

// WithOps adds both logging and call limiting via Chain.
func (o *Ops[S]) WithOps(maxCalls int) *S {
	return o.Chain(func(chain *core.App) {
		chain.With(logMiddleware).With(limitMiddleware(maxCalls))
	})
}

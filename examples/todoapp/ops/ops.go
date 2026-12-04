// Package ops provides logging and rate-limiting middleware helpers for App.
package ops

import (
	"context"
	"log/slog"
	"sync/atomic"

	"github.com/gowuwu/gowuwu"
)

// Ops adds .WithLog(), .WithLimit(), and .WithOps() to App chains.
type Ops[S any] struct{ gowuwu.Ext[S] }

// TooManyCalls is returned when the configured call limit is exceeded.
type TooManyCalls struct {
	gowuwu.Limited[TooManyCalls]
	RetryAfter int `http:"header=Retry-After"`
	Max        int `json:"max"`
}

func logMiddleware(ctx context.Context, _ gowuwu.NoInput, next gowuwu.Next) gowuwu.NoErrors {
	err := next(ctx)
	call := gowuwu.Current(ctx)
	slog.Info("call", "command", call.Command.String(), "channel", call.Channel, "err", err)
	return err
}

func limitMiddleware(maxCalls int) func(context.Context, gowuwu.NoInput, gowuwu.Next) gowuwu.Err[TooManyCalls] {
	var calls atomic.Int64
	return func(ctx context.Context, _ gowuwu.NoInput, next gowuwu.Next) gowuwu.Err[TooManyCalls] {
		if calls.Add(1) > int64(maxCalls) {
			return TooManyCalls{RetryAfter: 60, Max: maxCalls}
		}
		return next(ctx)
	}
}

// WithLog adds structured command call logging middleware.
func (o *Ops[S]) WithLog() *S { return o.With(logMiddleware) }

// WithLimit adds call-count limiting middleware.
func (o *Ops[S]) WithLimit(maxCalls int) *S { return o.With(limitMiddleware(maxCalls)) }

// WithOps adds both logging and call limiting via Chain.
func (o *Ops[S]) WithOps(maxCalls int) *S {
	return o.Chain(func(chain *gowuwu.App) {
		chain.With(logMiddleware).With(limitMiddleware(maxCalls))
	})
}

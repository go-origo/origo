// Package ops adds .WithLog(), .WithLimit() and .WithOps(), which adds both. It has no Setup.
package ops

import (
	"context"
	"log/slog"
	"sync/atomic"

	"github.com/gowuwu/gowuwu"
)

type Ops[S any] struct{ gowuwu.Ext[S] }

type TooManyCalls struct {
	gowuwu.Limited[TooManyCalls]
	RetryAfter int `http:"header=Retry-After"`
	Max        int `json:"max"`
}

func log(ctx context.Context, _ gowuwu.NoInput, next gowuwu.Next) gowuwu.NoErrors {
	err := next(ctx)
	call := gowuwu.Current(ctx)
	slog.Info("call", "command", call.Command.String(), "channel", call.Channel, "err", err)
	return err
}

// limit only counts the calls, so that tests are simple. It has no time.
func limit(max int) func(context.Context, gowuwu.NoInput, gowuwu.Next) gowuwu.Err[TooManyCalls] {
	var calls atomic.Int64
	return func(ctx context.Context, _ gowuwu.NoInput, next gowuwu.Next) gowuwu.Err[TooManyCalls] {
		if calls.Add(1) > int64(max) {
			return TooManyCalls{RetryAfter: 60, Max: max}
		}
		return next(ctx)
	}
}

func (o *Ops[S]) WithLog() *S          { return o.With(log) }
func (o *Ops[S]) WithLimit(max int) *S { return o.With(limit(max)) }

// WithOps adds two things, so it needs Chain.
func (o *Ops[S]) WithOps(max int) *S {
	return o.Chain(func(chain *gowuwu.App) { chain.With(log).With(limit(max)) })
}

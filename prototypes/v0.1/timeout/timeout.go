// Package timeout stops slow commands.
package timeout

import (
	"context"
	"errors"
	"time"

	"github.com/gowuwu/gowuwu"
)

var ErrTimeout = gowuwu.Timeout("the command took too long")

// Timeouts limits every command to 30 seconds.
type Timeouts[S any] struct{ gowuwu.Ext[S] }

// Timeout changes the limit for everything below. 0 means no limit.
func (t *Timeouts[S]) Timeout(d time.Duration) *S { return t.Set(limit(d)) }

type limit time.Duration

func (*Timeouts[S]) Extend(app *gowuwu.Group) { app.Each(apply) }

// apply runs once for every command, when the app is built.
func apply(cmd *gowuwu.Command) error {
	d, ok := cmd.Find[limit]() // the nearest one
	if !ok {
		d = limit(30 * time.Second)
	}
	if d == 0 {
		return nil
	}
	cmd.Errors = append(cmd.Errors, ErrTimeout) // for every document, such as OpenAPI
	cmd.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
		ctx, cancel := context.WithTimeout(c, time.Duration(d))
		defer cancel() // safe for streams too: next returns after the last item
		err := next(ctx)
		if errors.Is(err, context.DeadlineExceeded) {
			return ErrTimeout
		}
		return err
	})
	return nil
}

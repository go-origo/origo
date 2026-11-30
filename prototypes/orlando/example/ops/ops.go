// Package ops is an extension without methods of its own: it is only a function. It knows no
// channel.
package ops

import (
	"context"
	"log/slog"
	"time"

	"github.com/gowuwu/gowuwu"
)

// Monitor takes options, uses another extension, and adds a resource, a background job and a
// look at every command.
func Monitor(open func() (stop func()), work func(), seen func(command string)) func(*gowuwu.App) {
	return func(a *gowuwu.App) {
		a.Use(Log)
		a.Init(func(ctx context.Context) (func(context.Context) error, error) {
			stop := open()
			return func(context.Context) error { stop(); return nil }, nil
		})
		a.Start(func(ctx context.Context) error {
			work()
			<-ctx.Done()
			return nil
		})
		a.Each(func(cmd *gowuwu.Command) error {
			seen(cmd.Name)
			return nil
		})
	}
}

func Log(a *gowuwu.App) {
	a.Wrap(func(c *gowuwu.Ctx[gowuwu.NoInput], next gowuwu.Next) error {
		start := time.Now()
		err := next(c)
		slog.Info("call", "command", c.CommandName(), "channel", c.Channel(), "took", time.Since(start), "err", err)
		return err
	})
}

// Package cron is a cron channel. It uses only gowuwu's public API. STUB: only "@every 1m" really runs; five-part times don't.
package cron

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gowuwu/gowuwu"
)

// Jobs adds .Cron to every command.
type Jobs[S any] struct{ gowuwu.Ext[S] }

// Cron connects this command to these times.
func (j *Jobs[S]) Cron(times ...string) *S { return j.SetCommand(schedule(times)) }

type schedule []string

func (*Jobs[S]) Setup(app *gowuwu.App) {
	app.Each(expose).Ready(func() error {
		if links := app.Links("cron"); links != nil {
			app.Start(func(ctx context.Context) error { return start(ctx, links) })
		}
		return nil
	})
}

func expose(cmd *gowuwu.Command) error {
	times, ok := cmd.Find[schedule]()
	if !ok {
		return nil
	}
	for _, f := range cmd.Fields {
		if f.Required {
			return fmt.Errorf("cron: nothing can fill the required input %q", f.Name)
		}
	}
	for _, t := range times {
		if every(t) <= 0 && len(strings.Fields(t)) != 5 {
			return fmt.Errorf("cron: %q must have 5 parts, such as \"0 3 * * *\"", t)
		}
	}
	cmd.Expose("cron", cmd.Name)
	return nil
}

func every(t string) time.Duration {
	d, _ := time.ParseDuration(strings.TrimPrefix(t, "@every "))
	return d
}

func start(ctx context.Context, cmds []*gowuwu.Link) error {
	for _, cmd := range cmds {
		times, _ := cmd.Find[schedule]()
		for _, t := range times {
			if d := every(t); d > 0 {
				go func() {
					for ctx.Err() == nil {
						select {
						case <-ctx.Done():
						case <-time.After(d): // Run already logs unexpected errors
							_ = cmd.Run(ctx, gowuwu.Request{}, nil)
						}
					}
				}()
			}
		}
	}
	<-ctx.Done()
	if err := ctx.Err(); !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// Package cron is a cron channel. It uses only gowuwu's public API. STUB: only "@every 1m" really runs; five-part times don't.
package cron

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gowuwu/gowuwu"
)

// Jobs adds .Cron to every command.
type Jobs[S any] struct{ gowuwu.Ext[S] }

// Cron connects this command to these times.
func (j *Jobs[S]) Cron(times ...string) *S { return j.SetCommand(schedule(times)) }

type schedule []string

func (*Jobs[S]) Extend(app *gowuwu.Group) {
	app.Each(expose).Ready(func(cmds []*gowuwu.Command) error {
		if slices.ContainsFunc(cmds, func(cmd *gowuwu.Command) bool { _, ok := cmd.Exposed("cron"); return ok }) {
			app.Start(Start)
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

// Start is exported only so this prototype can be tested with a fake clock.
func Start(ctx context.Context, cmds []*gowuwu.Command) error {
	for _, cmd := range cmds {
		times, _ := cmd.Find[schedule]()
		for _, t := range times {
			if d := every(t); d > 0 {
				go func() {
					for ctx.Err() == nil {
						select {
						case <-ctx.Done():
						case <-time.After(d): // Run already logs unexpected errors
							_ = cmd.Run(ctx, gowuwu.Request{Channel: "cron"}, func(any) error { return nil })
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

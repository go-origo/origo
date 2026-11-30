// Package ops has extensions that need only the core: they work with or without HTTP.
package ops

import (
	"log/slog"
	"time"

	"github.com/gowuwu/gowuwu"
)

// Log is an extension that is only a function. Its rule runs around every command.
func Log(a *gowuwu.App) {
	a.Wrap(func(c *gowuwu.Ctx[gowuwu.NoInput], next gowuwu.Next) error {
		start := time.Now()
		err := next(c)
		slog.Info("call", "command", c.CommandName(), "channel", c.Channel(), "took", time.Since(start), "err", err)
		return err
	})
	a.Ready(func() error { // the last check before the start
		slog.Debug("ready", "commands", len(a.Commands()))
		return nil
	})
}

// Reason is a plain field: a tool argument on MCP, --reason on the CLI, query or body on HTTP.
type Reason struct {
	Reason string `validate:"max=200"`
}

type NeedsReason struct{ gowuwu.Invalid[NeedsReason] }

// Reasons asks the model to say why it calls a tool. Each chooses the commands before the start,
// so the input and the error of the rule are in OpenAPI only on the commands on MCP.
func Reasons(a *gowuwu.App) {
	a.Each(func(cmd *gowuwu.Command) error {
		if cmd.Exposed(gowuwu.MCP) {
			cmd.Wrap(needsReason, NeedsReason{})
		}
		return nil
	})
}

// Exposed chooses the command, not the call: the rule also runs when the same command comes
// from HTTP, so it checks the channel itself.
func needsReason(c *gowuwu.Ctx[Reason], next gowuwu.Next) error {
	if c.Channel() == gowuwu.MCP {
		if c.In.Reason == "" {
			return NeedsReason{}
		}
		slog.Info("tool", "command", c.CommandName(), "reason", c.In.Reason)
	}
	return next(c)
}

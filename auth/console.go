package auth

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

type pruneInput struct {
	// Hours is at most what a time.Duration holds.
	Hours core.Sometimes[int64] `json:"hours,omitzero" validate:"min=0,max=2562047"`
}

type pruneOutput struct {
	Deleted int64 `json:"deleted"`
	enabled bool
}

// CLIFormat writes what Laravel's command does.
func (o pruneOutput) CLIFormat(w io.Writer) error {
	message := fmt.Sprintf("%d expired personal access tokens deleted.", o.Deleted)
	switch {
	case !o.enabled:
		message = "Personal access tokens aren't enabled."
	case o.Deleted == 0:
		message = "No expired personal access tokens found."
	case o.Deleted == 1:
		message = "1 expired personal access token deleted."
	}
	_, err := fmt.Fprintln(w, message)
	return err
}

func (st *state) registerCommands(app *core.App) {
	if !app.HasChannel(channel.Key{}, "cli") {
		return
	}
	app.CLI("auth:prune-tokens").
		Doc(core.Doc{Summary: "Delete the personal access tokens that expired more than --hours=24 ago"}).
		Command(func(ctx context.Context, in pruneInput) (pruneOutput, core.NoErrors) {
			if !st.cfg.Tokens {
				return pruneOutput{}, nil
			}
			deleted, err := PruneTokens(ctx, time.Duration(in.Hours.Or(24))*time.Hour)
			return pruneOutput{deleted, true}, err
		})
}

package sentry_test

import (
	"context"
	"errors"
	"fmt"
	"strings"

	sentrygo "github.com/getsentry/sentry-go"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/sentry" // the import and SENTRY_DSN are all the setup
)

func refreshSearch(context.Context) error { return errors.New("search is offline") }

// An error the app handles, and one it returns, both reach Sentry when SENTRY_DSN is set.
func Example() {
	origo.Run(origo.Options[core.App]{
		Config: origo.Config{Channels: []core.Channel{cli.New(cli.Config{})}},
		Register: func(app *core.App) {
			app.CLI("orders:import").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				if err := refreshSearch(ctx); err != nil {
					origo.Report(ctx, fmt.Errorf("refresh search: %w", err))
				}
				return core.NoOutput{}, errors.New("the import file is corrupt")
			})
		},
	})
}

// BeforeSend removes what an error message may quote.
func ExampleConfig() {
	origo.Run(origo.Options[core.App]{
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[sentry.Config](cfg).BeforeSend = func(e *sentrygo.Event, _ *sentrygo.EventHint) *sentrygo.Event {
				for i := range e.Exception {
					e.Exception[i].Value = strings.ReplaceAll(e.Exception[i].Value, "ada@example.com", "[mail]")
				}
				return e
			}
		},
	})
}

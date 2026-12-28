package origo

import (
	"context"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// Errors configures the reports of unexpected errors: undeclared errors and panics of
// commands, on every channel, the errors passed to Report, and those of what runs around
// commands: panics that middleware.Recoverer catches, sessions that can't be loaded or
// saved, listeners of auth events, and work after a database commit. Failures a command
// declares, invalid input and a caller that went away are not reported. Both fields are
// optional.
type Errors struct {
	// Ignore returns true for an error that must be neither logged nor passed to Report
	// and to the modules. Clients get the same response.
	Ignore func(err error) bool
	// Report runs after the error is logged, to send it to a tracker of the app's own.
	// ctx is that of the invocation, so core.Current and AppOf read it. Report runs before
	// the client gets its response: it must not wait for a server. A panic in it, and an
	// error it passes to origo.Report with its ctx, are only logged. A panic of a command
	// arrives as a *core.PanicError.
	Report func(ctx context.Context, err error)
}

// Report logs err and passes it to Config.Errors.Report and to the modules that take
// errors, for an error that the app handles and carries on from:
//
//	if err := search.Index(ctx, post); err != nil {
//		origo.Report(ctx, fmt.Errorf("index post %d: %w", post.ID, err))
//	}
//
// An error that a command returns needs no Report. When a command returns the same error
// value it reported, it is logged again, but the hooks get it once; an error that wraps it
// is reported too. Report skips nil and what the server isn't at fault for: errors of the
// categories clients cause, such as not found or invalid, and the cancellation of a caller
// that went away.
//
// ctx is that of a command, of an HTTP request in web.Config.Middleware, or of an MCP
// resource or prompt. With one that belongs to no app, such as context.Background, the error
// is only logged. For work that outlives the command, use context.WithoutCancel(ctx).
func Report(ctx context.Context, err error) { core.Report(channel.Key{}, ctx, err) }

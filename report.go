package origo

import (
	"context"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// Errors configures the reports of unexpected errors: undeclared errors and panics of
// commands, on every channel, and the errors passed to Report. Failures a command
// declares, invalid input and a caller that went away are not reported. Both fields are
// optional.
type Errors struct {
	// Ignore returns true for an error that must be neither logged nor passed to Report
	// and to the modules. Clients get the same response.
	Ignore func(err error) bool
	// Report runs after the error is logged, to send it to a tracker of the app's own.
	// ctx is that of the invocation, so core.Current and AppOf read it. Report runs before
	// the client gets its response: it must not wait for a server. A panic in it is logged.
	// A panic of a command arrives as a *core.PanicError.
	Report func(ctx context.Context, err error)
}

// Report logs err and passes it to Config.Errors.Report and to the modules that take
// errors, for an error that the app handles and carries on from:
//
//	if err := search.Index(ctx, post); err != nil {
//		origo.Report(ctx, fmt.Errorf("index post %d: %w", post.ID, err))
//	}
//
// An error that a command returns needs no Report. When a command returns the error it
// reported, there is still one report. Report skips nil and what the server isn't at
// fault for: errors of the categories clients cause, such as not found or invalid, and
// the cancellation of a caller that went away.
//
// It panics when ctx does not belong to an app: that of a command, of an HTTP request in
// web.Config.Middleware, or of an MCP resource or prompt. context.Background does not.
func Report(ctx context.Context, err error) {
	if !core.Report(channel.Key{}, ctx, err) {
		panic("origo: Report: ctx is not from a command or request of an origo app")
	}
}

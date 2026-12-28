// Package job lets a module of this repository run its work as a background job without
// importing origo/queue, which brings River and PostgreSQL. Package queue sets the
// functions below; in an app without it Bind returns nil, and the module does the work
// itself, right after the commit when ctx has a transaction (package commit).
//
// A module names its job <module>.deliver and binds it in origo.Module.Setup:
//
//	Setup: func(app *core.App, st *state) error {
//		chain, err := job.Bind(app, "sms.deliver", job.Options{Attempts: 3})
//		if chain == nil || err != nil {
//			return err
//		}
//		chain.Command(st.deliver)
//		st.queued = true
//		return nil
//	}
//
// An error of the command with a method Permanent() bool that returns true gives up the job,
// and one with a method RetryAfter() time.Duration that returns more than zero runs it again
// after that long without using up an attempt.
//
// The command is a method of the state: a function that reads the state from ctx, through
// the variable of origo.Register, would be an initialization cycle.
package job

import (
	"context"
	"fmt"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// Options configure a job.
type Options struct {
	// Queue is where the job waits. Empty is the default queue or, in an app that does
	// not configure that one, the first by name of those it does.
	Queue string
	// Attempts is how often the job runs before it is given up, at least 1.
	Attempts int
	// Backoff is the wait before each retry; the last one repeats.
	Backoff []time.Duration
}

// Bind starts the chain of a job, for the module to close with Command. It returns nil
// in an app without the queue channel, and an error when the app has that channel from a
// release of origo/queue that does not set Bind: the module would do the work itself, once,
// without telling anyone.
var Bind = func(app *core.App, name string, o Options) (*core.App, error) {
	if app.HasChannel(channel.Key{}, "queue") {
		return nil, fmt.Errorf("the app has a queue channel, but its origo/queue is too old to run the job %q: update github.com/go-origo/origo/queue", name)
	}
	return nil, nil
}

// Dispatch queues a job that Bind bound, after delay at the earliest. Inside a database
// transaction it joins the transaction.
var Dispatch = func(ctx context.Context, name string, in any, delay time.Duration) error {
	return fmt.Errorf("origo: job %q: the app has no queue channel", name)
}

// DispatchMany is Dispatch for several inputs of one job, without a delay: all of them are
// queued, or none.
var DispatchMany = func(ctx context.Context, name string, ins []any) error {
	return fmt.Errorf("origo: job %q: the app has no queue channel", name)
}

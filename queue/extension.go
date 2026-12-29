package queue

import (
	"context"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// Queue is the extension that lets an app bind background jobs. Embed it in App, next to
// core.Core:
//
//	type App struct {
//		core.Core[App]
//		queue.Queue[App]
//	}
//
// It adds QUEUE, ONQUEUED and WithQUEUE to the chains and, to an app with the cli channel, CLI-only
// commands:
//
//   - queue:work works the queues without serving the other channels, with --queue=a,b,
//     --workers=N, --stop-when-empty, --max-jobs=N and --max-time=1h, after which it lets
//     running jobs finish and exits;
//   - queue:stats counts the jobs of each queue;
//   - queue:failed [--limit=50] lists the jobs that were given up, queue:retry --id=N or
//     --all queues them again, queue:forget --id=N deletes one, and queue:flush
//     [--older=48h] deletes all, with the batches that ended. Failed jobs are kept until
//     then, so run it with --older from a cron job;
//   - queue:pause and queue:resume --queue=a stop and restart the start of new jobs, on
//     every worker, within seconds ("*" for all queues);
//   - queue:clear --queue=a deletes the jobs waiting in a queue.
//
// A job of a batch that queue:forget, queue:flush or queue:clear deletes counts as given
// up: Then does not run, Catch and Finally do, and the other jobs go on.
type Queue[S any] struct{ core.Ext[S] }

// Setup registers the commands of the queue in an app with the cli channel.
func (q *Queue[S]) Setup(app *core.App) error {
	if app.HasChannel(channel.Key{}, "cli") {
		register(app)
	}
	return nil
}

// QUEUE is the name of a background job, such as "emails.welcome", which Job dispatches.
// Before Branch it is a prefix joined with ".". Options such as Attempts configure the job;
// before Branch they apply to every job in it.
func (q *Queue[S]) QUEUE(name string, opts ...JobOption) *S {
	return q.Connect(channel.Key{}, "queue", name, channelOptions(opts...)...)
}

// ONQUEUED runs the command as the job name when event is dispatched. The job is queued in
// the transaction that dispatches the event, survives a crash and is retried as opts say.
// ON of core.Core runs it at once instead, without a job:
//
//	a.ONQUEUED(orders.Paid, "orders.invoice", queue.Attempts(5)).Command(orders.SendInvoice)
func (q *Queue[S]) ONQUEUED(event core.EventSpec, name string, opts ...JobOption) *S {
	return q.ConnectEvent(channel.Key{}, event, "queue", name, channelOptions(opts...)...)
}

// WithQUEUE adds a middleware that runs, and adds inputs and errors, only on queued jobs.
func (q *Queue[S]) WithQUEUE[I any, L core.Failures](m func(context.Context, I, core.Next) core.Result[L]) *S {
	return q.WithChannel(channel.Key{}, "queue", m)
}

func channelOptions(opts ...JobOption) []core.ChannelOption {
	all := make([]core.ChannelOption, len(opts))
	for i, o := range opts {
		all[i] = core.ChannelOption(o)
	}
	return all
}

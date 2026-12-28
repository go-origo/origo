package sms

import (
	"context"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/commit"
	"github.com/go-origo/origo/internal/job"
)

const deliverJob = "sms.deliver"

func setup(app *core.App, st *state) error {
	chain, err := job.Bind(app, deliverJob, job.Options{
		Queue: st.queue, Attempts: 3, Backoff: []time.Duration{10 * time.Second, time.Minute},
	})
	if chain == nil || err != nil {
		return err
	}
	chain.Doc(core.Doc{Summary: "Send a queued text message"}).Command(st.deliver)
	st.queued = true
	return nil
}

// Queued is a message that Send left for a worker.
type Queued struct {
	Sender  string  `json:"sender,omitzero"`
	Message Message `json:"message"`
}

// QueueRecorder is an optional Transport extension (used by smstest.Fake) that records the
// queued messages, after the commit of a transaction, instead of queuing them.
type QueueRecorder interface {
	Transport
	RecordQueued(ctx context.Context, q Queued, delay time.Duration) error
}

// ShouldQueue is implemented by a Texter that Send delivers in the background, on a worker
// of origo/queue, so that the caller does not wait for the provider:
//
//	func (OrderShipped) ShouldQueue() bool { return true }
//
// The caller sends every text the same way. Send still validates the message, so an invalid
// number fails there, but a failure of the provider reaches only the worker. Inside
// db.Transaction the message leaves only if the transaction commits. An app with the queue
// channel, queue.New() in origo.Config.Channels, needs nothing else: this package binds the
// job, "sms.deliver".
//
// A worker tries three times, 10 seconds and then a minute apart, and queue:failed lists
// what it gives up. An *Error that is Permanent, such as a refused recipient, is given up at
// once. So is ErrUnconfirmed: Twilio takes no idempotency key, so a message is not sent again
// after a server error or a lost answer, since people could get it twice. Telnyx knows
// Message.ID, and gets another attempt.
//
// A rate limit, or a sender with too many messages waiting, uses up no attempt: the message
// waits for as long as the provider asks, or a minute, as often as it takes, so a large batch
// leaves at the pace of the provider.
//
// Without the queue channel Send delivers the message itself, once: after the commit of the
// transaction of ctx, where a failure goes to db.Config.AfterCommitError, or at once.
//
// The jobs table holds the number and the text as plain text until the job is deleted, so
// leave ShouldQueue out of login codes.
type ShouldQueue interface {
	Texter
	ShouldQueue() bool
}

// Delay queues the message, also one without ShouldQueue, and makes it wait d before the
// first attempt. SendNow and an app without the queue channel ignore it.
func (p Pending) Delay(d time.Duration) Pending {
	p.delay = d
	return p
}

// queues reports whether Send leaves m to a worker.
func (p Pending) queues(m Texter) bool {
	q, ok := m.(ShouldQueue)
	return p.delay > 0 || ok && q.ShouldQueue()
}

func (st *state) enqueue(ctx context.Context, p Pending, s sender, msg Message) error {
	q := Queued{Sender: p.sender, Message: msg}
	recorder, recorded := s.transport.(QueueRecorder)
	if !recorded && st.queued {
		return job.Dispatch(ctx, deliverJob, q, p.delay)
	}
	run := func(ctx context.Context) error { return st.send(ctx, s, msg) }
	if recorded {
		run = func(ctx context.Context) error { return recorder.RecordQueued(ctx, q, p.delay) }
	}
	if tx := commit.From(ctx); tx != nil {
		return tx.Defer(ctx, run)
	}
	if recorded {
		return run(ctx)
	}
	return st.sendNow(ctx, s, msg)
}

// deliver is the job of a queued message. Its message was validated when it was queued.
func (st *state) deliver(ctx context.Context, in Queued) (core.NoOutput, core.NoErrors) {
	s, err := st.sender(in.Sender)
	if err == nil {
		err = st.send(ctx, s, in.Message)
	}
	return core.NoOutput{}, err
}

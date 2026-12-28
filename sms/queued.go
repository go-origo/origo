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

// Queued is a message that Queue left for a worker.
type Queued struct {
	Sender  string  `json:"sender,omitzero"`
	Message Message `json:"message"`
}

// QueueRecorder is an optional Transport extension (used by smstest.Fake) that records the
// messages of Queue, after the commit of a transaction, instead of queuing them.
type QueueRecorder interface {
	Transport
	RecordQueued(ctx context.Context, q Queued, delay time.Duration) error
}

// Delay makes Queue wait d before the first attempt to send. It has no effect on Send, or
// in an app without the queue channel.
func (p Pending) Delay(d time.Duration) Pending {
	p.delay = d
	return p
}

// Queue validates the message as Send does and leaves its delivery to a worker of
// origo/queue, so that the caller does not wait for the provider. Inside db.Transaction the
// message leaves only if the transaction commits. An app with the queue channel, queue.New()
// in origo.Config.Channels, needs nothing else: this package binds the job, "sms.deliver".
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
// Without the queue channel Queue sends the message itself, once: after the commit of the
// transaction of ctx, where a failure goes to db.Config.AfterCommitError, or at once.
//
// The jobs table holds the number and the text as plain text until the job is deleted. Send
// login codes with Send.
func (p Pending) Queue(ctx context.Context, text string) error {
	st, err := module.From(ctx)
	if err != nil {
		return err
	}
	s, msg, err := st.build(p, text)
	if err != nil {
		return err
	}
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

// deliver is the job of Queue. Its message was validated when it was queued.
func (st *state) deliver(ctx context.Context, in Queued) (core.NoOutput, core.NoErrors) {
	s, err := st.sender(in.Sender)
	if err == nil {
		err = st.send(ctx, s, in.Message)
	}
	return core.NoOutput{}, err
}

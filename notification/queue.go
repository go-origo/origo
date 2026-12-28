package notification

import (
	"context"
	"encoding/json/jsontext"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/commit"
	"github.com/go-origo/origo/internal/job"
)

const deliverJob = "notification.deliver"

func setup(app *core.App, st *state) error {
	chain, err := job.Bind(app, deliverJob, job.Options{
		Queue: st.cfg.Queue, Attempts: 3, Backoff: []time.Duration{10 * time.Second, time.Minute},
	})
	if chain == nil || err != nil {
		return err
	}
	chain.Doc(core.Doc{Summary: "Send a queued notification on one channel"}).Command(st.deliver)
	st.queued = true
	return nil
}

// ShouldQueue is implemented by a Notification that Send delivers in the background, on
// workers of origo/queue, so that the caller does not wait for the providers:
//
//	func (InvoicePaid) ShouldQueue() bool { return true }
//
// The caller sends every notification the same way. Send still builds and checks the
// messages, so an invalid one fails there, but a failure of a provider reaches only the
// worker. Inside db.Transaction the messages leave only if the transaction commits. An app
// with the queue channel, queue.New() in origo.Config.Channels, needs nothing else: this
// package binds the job, "notification.deliver".
//
// There is one job for each user and channel, queued all or none, so that a Slack that is down
// does not repeat the email. A worker tries three times, 10 seconds and then a minute apart,
// and queue:failed lists what it gives up. An *Error that is Permanent, such as a refused
// message, is given up at once. When the receiver says how long to wait, as with a 429 and
// Retry-After, the message waits that long and keeps its attempts.
//
// An attempt whose answer was lost can deliver twice, but not to the inbox, which stores a
// notification once, nor through a receiver that knows Delivery.ID: webhooks get it as the
// Idempotency-Key, and Resend as the ID of the email.
//
// Without the queue channel Send delivers the messages itself, once: after the commit of the
// transaction of ctx, where a failure goes to db.Config.AfterCommitError, or at once.
//
// The jobs table holds each message with its address as plain text until the job is deleted,
// so leave ShouldQueue out of login codes and password reset links.
type ShouldQueue interface {
	ShouldQueue() bool
}

// queued is the input of the job. The JSON of the channel stays as it is encoded, so that a
// message is decoded only by its channel.
type queued struct {
	ID           string         `json:"id"`
	Notification string         `json:"notification"`
	Channel      string         `json:"channel"`
	Recipient    string         `json:"recipient,omitzero"`
	CreatedAt    time.Time      `json:"created_at"`
	To           jsontext.Value `json:"to"`
	Message      jsontext.Value `json:"message"`
}

func (st *state) enqueue(ctx context.Context, items []item) error {
	if len(items) == 0 {
		return nil
	}
	run := func(ctx context.Context) error { return st.sendAll(ctx, items) }
	if fake := st.cfg.fake; fake != nil || st.queued {
		// Encoded for the fake too, so that a test finds a message that can't be queued.
		jobs, err := encode(items)
		if err != nil {
			return err
		}
		if fake == nil {
			return job.DispatchMany(ctx, deliverJob, jobs)
		}
		run = func(ctx context.Context) error {
			for _, i := range items {
				if err := fake.Queue(ctx, i.seam()); err != nil {
					return err
				}
			}
			return nil
		}
	}
	if tx := commit.From(ctx); tx != nil {
		return tx.Defer(ctx, run)
	}
	return run(ctx)
}

func encode(items []item) ([]any, error) {
	jobs := make([]any, len(items))
	var failed []*Error
	for n, i := range items {
		to, err := channel.MarshalJSON(i.to)
		var message []byte
		if err == nil {
			message, err = channel.MarshalJSON(i.message)
		}
		if err != nil {
			failed = append(failed, complete(i.Delivery, &Error{Kind: ErrInvalid, Detail: "encode the message for the queue", Err: err}, nil))
		}
		jobs[n] = queued{i.ID, i.Notification, i.Channel, i.Recipient, i.CreatedAt, to, message}
	}
	if len(failed) > 0 {
		return nil, &SendError{Failed: failed}
	}
	return jobs, nil
}

// deliver is the job of one message.
func (st *state) deliver(ctx context.Context, in queued) (core.NoOutput, core.NoErrors) {
	d := Delivery{ID: in.ID, Notification: in.Notification, Channel: in.Channel, Recipient: in.Recipient, CreatedAt: in.CreatedAt}
	i, err := st.decode(d, in)
	if err == nil {
		// The configuration can have changed since Send.
		err = i.check(ctx)
	}
	if err != nil {
		return core.NoOutput{}, st.fail(ctx, d, err)
	}
	if err := st.send(ctx, i); err != nil {
		return core.NoOutput{}, err
	}
	return core.NoOutput{}, nil
}

func (st *state) decode(d Delivery, in queued) (item, error) {
	c, ok := st.channels[d.Channel]
	if !ok {
		return item{}, st.unknown("the app has no longer this channel")
	}
	to, message, err := c.decode(in.To, in.Message)
	if err != nil {
		return item{}, &Error{Kind: ErrInvalid, Detail: "decode the message", Err: err}
	}
	return item{Delivery: d, channel: c, to: to, message: message}, nil
}

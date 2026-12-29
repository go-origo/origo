package mail

import (
	"cmp"
	"context"
	"time"
	"uuid"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/commit"
	"github.com/go-origo/origo/internal/job"
)

// deliverJob is the job of a ShouldQueue mailable. It is not mail.send, the name with which apps bind
// Deliver themselves.
const deliverJob = "mail.deliver"

func setup(app *core.App, st *state) error {
	chain, err := job.Bind(app, deliverJob, job.Options{
		Queue: st.queue, Attempts: 3, Backoff: []time.Duration{10 * time.Second, time.Minute},
	})
	if chain == nil || err != nil {
		return err
	}
	chain.Doc(core.Doc{Summary: "Send a queued email"}).Command(st.deliver)
	st.queued = true
	return nil
}

// QueueRecorder is an optional Transport extension (used by mailtest.Fake) that records
// the queued messages, after the commit of a transaction, instead of queuing them.
type QueueRecorder interface {
	Transport
	RecordQueued(ctx context.Context, q Queued, delay time.Duration, m Mailable) error
}

// ShouldQueue is implemented by a Mailable that Send delivers in the background, on a
// worker of origo/queue, so that the caller does not wait for the provider:
//
//	func (OrderShipped) ShouldQueue() bool { return true }
//
// The caller sends every mailable the same way. Send still builds and validates the
// message, so an invalid one fails there, but a failure of the provider reaches only the
// worker. Inside db.Transaction the message leaves only if the transaction commits. An app
// with the queue channel, queue.New() in origo.Config.Channels, needs nothing else: this
// package binds the job, "mail.deliver".
//
// A worker tries three times, 10 seconds and then a minute apart, and queue:failed lists
// what it gives up. An *Error that is Permanent, such as a refused recipient or API key, is
// given up at once. When the provider limits the rate and says how long to wait, as Resend
// does, the message waits that long and keeps its attempts. An attempt whose answer was
// lost can deliver the email twice, except through a provider that knows Message.ID, such
// as Resend.
//
// Without the queue channel Send delivers the message itself, once: after the commit of the
// transaction of ctx, where a failure goes to db.Config.AfterCommitError, or at once.
//
// The jobs table holds the message as plain text, attachments included, until the job is
// deleted. Leave ShouldQueue out of login codes and password reset links, unless that is
// acceptable.
type ShouldQueue interface {
	Mailable
	ShouldQueue() bool
}

// Delay queues the message, also one whose mailable has no ShouldQueue, and makes it wait d
// before the first attempt. SendNow, Queued and an app without the queue channel ignore it.
func (p Pending) Delay(d time.Duration) Pending {
	p.delay = d
	return p
}

// queues reports whether Send leaves m to a worker.
func (p Pending) queues(m Mailable) bool {
	q, ok := m.(ShouldQueue)
	return p.delay > 0 || ok && q.ShouldQueue()
}

func (st *state) enqueue(ctx context.Context, p Pending, entry mailerEntry, msg Message, m Mailable) error {
	msg.ID = cmp.Or(msg.ID, uuid.NewV7().String())
	q := Queued{Mailer: p.mailer, Message: msg}
	run := func(ctx context.Context) error { return st.send(ctx, entry, msg, m) }
	if recorder, ok := entry.transport.(QueueRecorder); ok {
		run = func(ctx context.Context) error { return recorder.RecordQueued(ctx, q, p.delay, m) }
	} else if st.queued {
		return job.Dispatch(ctx, deliverJob, q, p.delay)
	}
	if tx := commit.From(ctx); tx != nil {
		return tx.Defer(ctx, run)
	}
	return run(ctx)
}

// Queued is a message ready to be sent later, the input of Deliver.
type Queued struct {
	Mailer  string  `json:"mailer,omitzero"`
	Message Message `json:"message"`
}

// Queued builds and validates m as Send does, without sending it, for a job of the app's
// own, with other attempts or middleware than that of ShouldQueue. With origo/queue, bind Deliver
// to a job and dispatch it:
//
//	var Mail = queue.Job[mail.Queued]("mail.send")
//
//	// routes.Register
//	a.QUEUE("mail.send").Command(mail.Deliver)
//
//	// any command, also inside db.Transaction
//	msg, err := mail.To(user).Queued(ctx, WelcomeMail{User: user})
//	if err != nil {
//		return err
//	}
//	return Mail.Dispatch(ctx, msg)
//
// The queue stores the whole message, attachments included, so what it says, such as a
// password reset link, is in the database until the job is deleted. A job can run twice,
// and so can its email arrive twice: set Message.ID, which Queued leaves as it is, to send
// each attempt with the same one.
func (p Pending) Queued(ctx context.Context, m Mailable) (Queued, error) {
	st, err := module.From(ctx)
	if err != nil {
		return Queued{}, err
	}
	_, msg, err := st.build(ctx, p, m)
	if err != nil {
		return Queued{}, err
	}
	return Queued{Mailer: p.mailer, Message: msg}, nil
}

// Deliver is a command that sends a Queued message.
func Deliver(ctx context.Context, in Queued) (core.NoOutput, core.NoErrors) {
	st, err := module.From(ctx)
	if err != nil {
		return core.NoOutput{}, err
	}
	out, failed := st.deliver(ctx, in)
	return out, failed
}

func (st *state) deliver(ctx context.Context, in Queued) (core.NoOutput, core.NoErrors) {
	entry, msg, err := st.build(ctx, Use(in.Mailer), in.Message)
	if err == nil {
		err = st.send(ctx, entry, msg, in.Message)
	}
	return core.NoOutput{}, err
}

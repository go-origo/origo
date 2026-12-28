// Package mailtest records the messages an app sends and queues, in memory:
//
//	opts, sent := mailtest.Isolate(bootstrap.Options())
//	c := origotest.New(t, opts)
//	c.HTTP("POST /orders/42/ship").OK()
//	mailtest.AssertQueued[mails.OrderShipped](t, sent)
//
// No queued message leaves the test: it needs neither a database nor a worker.
package mailtest

import (
	"context"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/mail"
)

// Recorded is a delivered or queued message and its originating mailable and mailer.
type Recorded struct {
	Mailer   string
	Message  mail.Message
	Mailable mail.Mailable
	// Delay is that of mail.Pending.Delay, for a queued message.
	Delay time.Duration
}

// Fake records deliveries and queued messages in memory.
type Fake struct {
	mu       sync.Mutex
	messages []Recorded
	queued   []Recorded
	next     error
}

// New returns an empty fake transport.
func New() *Fake { return &Fake{} }

type named struct {
	f    *Fake
	name string
}

func (n named) Send(ctx context.Context, msg mail.Message) error {
	return n.f.record(ctx, n.name, msg, nil)
}
func (n named) SendMailable(ctx context.Context, msg mail.Message, m mail.Mailable) error {
	return n.f.record(ctx, n.name, msg, m)
}

func (n named) RecordQueued(ctx context.Context, q mail.Queued, delay time.Duration, m mail.Mailable) error {
	return n.f.RecordQueued(ctx, q, delay, m)
}

// For returns a transport recording deliveries under mailer.
func (f *Fake) For(mailer string) mail.MailableTransport { return named{f, mailer} }

// Isolate replaces the app's mail transports after its configuration runs.
func Isolate[S any](o origo.Options[S]) (origo.Options[S], *Fake) {
	f := New()
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		c := origo.Section[mail.Config](cfg)
		c.Transport = f
		c.Mailers = maps.Clone(c.Mailers)
		for name, mc := range c.Mailers {
			mc.Transport = f.For(name)
			c.Mailers[name] = mc
		}
	}
	return o, f
}

func clone(m mail.Message) mail.Message {
	m.To = slices.Clone(m.To)
	m.Cc = slices.Clone(m.Cc)
	m.Bcc = slices.Clone(m.Bcc)
	m.ReplyTo = slices.Clone(m.ReplyTo)
	m.Headers = maps.Clone(m.Headers)
	m.Metadata = maps.Clone(m.Metadata)
	m.Tags = slices.Clone(m.Tags)
	m.Attachments = slices.Clone(m.Attachments)
	for i := range m.Attachments {
		m.Attachments[i].Data = slices.Clone(m.Attachments[i].Data)
	}
	return m
}
func (f *Fake) record(ctx context.Context, name string, msg mail.Message, m mail.Mailable) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.next != nil {
		err := f.next
		f.next = nil
		return err
	}
	f.messages = append(f.messages, Recorded{Mailer: name, Message: clone(msg), Mailable: m})
	return nil
}

// Send records a message.
func (f *Fake) Send(ctx context.Context, msg mail.Message) error { return f.record(ctx, "", msg, nil) }

// SendMailable records a message and its originating mailable.
func (f *Fake) SendMailable(ctx context.Context, msg mail.Message, m mail.Mailable) error {
	return f.record(ctx, "", msg, m)
}

// RecordQueued records a message of mail.Queue. The mail module calls it after the commit
// of a transaction.
func (f *Fake) RecordQueued(_ context.Context, q mail.Queued, delay time.Duration, m mail.Mailable) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queued = append(f.queued, Recorded{Mailer: q.Mailer, Message: clone(q.Message), Mailable: m, Delay: delay})
	return nil
}

// Messages returns a copy of the sent messages, without the queued ones.
func (f *Fake) Messages() []Recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return copied(f.messages)
}

// Queued returns a copy of the queued messages.
func (f *Fake) Queued() []Recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return copied(f.queued)
}

func copied(records []Recorded) []Recorded {
	out := slices.Clone(records)
	for i := range out {
		out[i].Message = clone(out[i].Message)
	}
	return out
}

// Reset clears the recorded messages, sent and queued, and any pending FailNext error.
func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages, f.queued, f.next = nil, nil, nil
}

// FailNext makes the next delivery fail without recording it.
func (f *Fake) FailNext(err error) { f.mu.Lock(); defer f.mu.Unlock(); f.next = err }

func matches[M mail.Mailable](r Recorded, predicates []func(M, mail.Message) bool) bool {
	m, ok := r.Mailable.(M)
	if !ok {
		return false
	}
	for _, p := range predicates {
		if !p(m, r.Message) {
			return false
		}
	}
	return true
}

func contains[M mail.Mailable](records []Recorded, predicates []func(M, mail.Message) bool) bool {
	return slices.ContainsFunc(records, func(r Recorded) bool { return matches(r, predicates) })
}

// AssertSent fails if no matching mailable was delivered. A queued one does not count: see
// AssertQueued.
func AssertSent[M mail.Mailable](t testing.TB, f *Fake, match ...func(M, mail.Message) bool) {
	t.Helper()
	if contains(f.Messages(), match) {
		return
	}
	if contains(f.Queued(), match) {
		t.Fatalf("%T was queued, not sent: use AssertQueued", *new(M))
	}
	t.Fatalf("no matching %T was sent", *new(M))
}

// AssertNotSent fails if a matching mailable was delivered or queued.
func AssertNotSent[M mail.Mailable](t testing.TB, f *Fake, match ...func(M, mail.Message) bool) {
	t.Helper()
	if contains(f.Messages(), match) {
		t.Fatalf("unexpected %T was sent", *new(M))
	}
	AssertNotQueued(t, f, match...)
}

// AssertQueued fails if no matching mailable was queued with mail.Queue.
func AssertQueued[M mail.Mailable](t testing.TB, f *Fake, match ...func(M, mail.Message) bool) {
	t.Helper()
	if contains(f.Queued(), match) {
		return
	}
	if contains(f.Messages(), match) {
		t.Fatalf("%T was sent, not queued: use AssertSent", *new(M))
	}
	t.Fatalf("no matching %T was queued", *new(M))
}

// AssertNotQueued fails if a matching mailable was queued.
func AssertNotQueued[M mail.Mailable](t testing.TB, f *Fake, match ...func(M, mail.Message) bool) {
	t.Helper()
	if contains(f.Queued(), match) {
		t.Fatalf("unexpected %T was queued", *new(M))
	}
}

// AssertSentTo fails if no message was sent to email.
func AssertSentTo(t testing.TB, f *Fake, email string) {
	t.Helper()
	for _, r := range f.Messages() {
		if r.Message.HasTo(email) {
			return
		}
	}
	t.Fatalf("no message sent to %s", email)
}

// AssertSentCount fails if the delivery count differs from want.
func AssertSentCount(t testing.TB, f *Fake, want int) {
	t.Helper()
	if got := len(f.Messages()); got != want {
		t.Fatalf("sent %d messages, want %d", got, want)
	}
}

// AssertQueuedCount fails if the number of queued messages differs from want.
func AssertQueuedCount(t testing.TB, f *Fake, want int) {
	t.Helper()
	if got := len(f.Queued()); got != want {
		t.Fatalf("queued %d messages, want %d", got, want)
	}
}

// AssertNothingSent fails if any message was delivered or queued.
func AssertNothingSent(t testing.TB, f *Fake) {
	t.Helper()
	AssertSentCount(t, f, 0)
	AssertQueuedCount(t, f, 0)
}

// Run checks the transport's basic delivery and cancellation contract.
func Run(t *testing.T, tr mail.Transport) {
	t.Helper()
	msg := mail.Message{From: mail.Addr("sender@example.com"), To: []mail.Address{mail.Addr("recipient@example.com")}, Subject: "Test", Text: "Hello"}
	t.Run("Send", func(t *testing.T) {
		if err := tr.Send(t.Context(), msg); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("Canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := tr.Send(ctx, msg); err == nil {
			t.Fatal("canceled send succeeded")
		}
	})
}

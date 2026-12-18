// Package mailtest provides an in-memory mail transport and assertions.
package mailtest

import (
	"context"
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/mail"
)

// Recorded is a delivered message and its originating mailable and mailer.
type Recorded struct {
	Mailer   string
	Message  mail.Message
	Mailable mail.Mailable
}

// Fake records deliveries in memory.
type Fake struct {
	mu       sync.Mutex
	messages []Recorded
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
	f.messages = append(f.messages, Recorded{name, clone(msg), m})
	return nil
}

// Send records a message.
func (f *Fake) Send(ctx context.Context, msg mail.Message) error { return f.record(ctx, "", msg, nil) }

// SendMailable records a message and its originating mailable.
func (f *Fake) SendMailable(ctx context.Context, msg mail.Message, m mail.Mailable) error {
	return f.record(ctx, "", msg, m)
}

// Messages returns a copy of the recorded messages.
func (f *Fake) Messages() []Recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := slices.Clone(f.messages)
	for i := range out {
		out[i].Message = clone(out[i].Message)
	}
	return out
}

// Reset clears recorded messages and any pending FailNext error.
func (f *Fake) Reset() { f.mu.Lock(); defer f.mu.Unlock(); f.messages = nil; f.next = nil }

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

// AssertSent fails if no matching mailable was delivered.
func AssertSent[M mail.Mailable](t testing.TB, f *Fake, match ...func(M, mail.Message) bool) {
	t.Helper()
	for _, r := range f.Messages() {
		if matches(r, match) {
			return
		}
	}
	t.Fatalf("no matching %T was sent", *new(M))
}

// AssertNotSent fails if a matching mailable was delivered.
func AssertNotSent[M mail.Mailable](t testing.TB, f *Fake, match ...func(M, mail.Message) bool) {
	t.Helper()
	for _, r := range f.Messages() {
		if matches(r, match) {
			t.Fatalf("unexpected %T was sent", *new(M))
		}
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

// AssertNothingSent fails if any message was delivered.
func AssertNothingSent(t testing.TB, f *Fake) { t.Helper(); AssertSentCount(t, f, 0) }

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

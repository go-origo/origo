// Package smstest records the text messages an app sends and queues, in memory:
//
//	opts, texts := smstest.Isolate(bootstrap.Options())
//	c := origotest.New(t, opts)
//	c.HTTP("POST /login/code", origotest.JSON(in)).OK()
//	smstest.AssertSent(t, texts, "+15555550123")
//
// The messages are validated as real ones, so a bad number still fails. No queued message
// leaves the test: it needs neither a database nor a worker.
package smstest

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/sms"
)

// Recorded is a sent or queued message and its named sender, "" for the default one.
type Recorded struct {
	Sender  string
	Message sms.Message
	// Delay is that of sms.Pending.Delay, for a queued message.
	Delay time.Duration
}

// Fake records text messages in memory.
type Fake struct {
	mu     sync.Mutex
	sent   []Recorded
	queued []Recorded
	next   error
}

// transport is the Fake under the name of a sender.
type transport struct {
	*Fake
	name string
}

func (t transport) Send(ctx context.Context, msg sms.Message) error {
	return t.record(ctx, t.name, msg)
}

// Isolate replaces the app's sms transports after its configuration runs.
func Isolate[S any](o origo.Options[S]) (origo.Options[S], *Fake) {
	f := &Fake{}
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		c := origo.Section[sms.Config](cfg)
		c.Transport = f
		c.Senders = maps.Clone(c.Senders)
		for name, sc := range c.Senders {
			sc.Transport = transport{f, name}
			c.Senders[name] = sc
		}
	}
	return o, f
}

func (f *Fake) record(ctx context.Context, sender string, msg sms.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.next; err != nil {
		f.next = nil
		return err
	}
	f.sent = append(f.sent, Recorded{Sender: sender, Message: msg})
	return nil
}

// Send records a message.
func (f *Fake) Send(ctx context.Context, msg sms.Message) error { return f.record(ctx, "", msg) }

// RecordQueued records a message of Pending.Queue. The sms module calls it after the commit
// of a transaction.
func (f *Fake) RecordQueued(_ context.Context, q sms.Queued, delay time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queued = append(f.queued, Recorded{Sender: q.Sender, Message: q.Message, Delay: delay})
	return nil
}

// Messages returns a copy of the sent messages, without the queued ones.
func (f *Fake) Messages() []Recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

// Queued returns a copy of the queued messages.
func (f *Fake) Queued() []Recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.queued)
}

// FailNext makes the next Send fail with err without recording it.
func (f *Fake) FailNext(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next = err
}

func contains(records []Recorded, to string, match []func(sms.Message) bool) bool {
	return slices.ContainsFunc(records, func(r Recorded) bool {
		return r.Message.To == to && !slices.ContainsFunc(match, func(m func(sms.Message) bool) bool { return !m(r.Message) })
	})
}

// describe lists what f recorded, for the failure of an assertion.
func (f *Fake) describe() string {
	var b strings.Builder
	for _, r := range f.Messages() {
		fmt.Fprintf(&b, "\n  sent to %s: %q", r.Message.To, r.Message.Text)
	}
	for _, r := range f.Queued() {
		fmt.Fprintf(&b, "\n  queued to %s: %q", r.Message.To, r.Message.Text)
	}
	if b.Len() == 0 {
		return " nothing"
	}
	return b.String()
}

// AssertSent fails if no message to the number to, in E.164 form, was sent for which every
// match returns true. A queued one does not count: see AssertQueued.
func AssertSent(t testing.TB, f *Fake, to string, match ...func(sms.Message) bool) {
	t.Helper()
	if contains(f.Messages(), to, match) {
		return
	}
	if contains(f.Queued(), to, match) {
		t.Fatalf("the message to %s was queued, not sent: use AssertQueued", to)
	}
	t.Fatalf("no matching message to %s was sent, recorded:%s", to, f.describe())
}

// AssertQueued fails if no message to the number to, in E.164 form, was queued for which
// every match returns true.
func AssertQueued(t testing.TB, f *Fake, to string, match ...func(sms.Message) bool) {
	t.Helper()
	if contains(f.Queued(), to, match) {
		return
	}
	if contains(f.Messages(), to, match) {
		t.Fatalf("the message to %s was sent, not queued: use AssertSent", to)
	}
	t.Fatalf("no matching message to %s was queued, recorded:%s", to, f.describe())
}

// AssertSentCount fails if the number of sent messages differs from want.
func AssertSentCount(t testing.TB, f *Fake, want int) {
	t.Helper()
	if got := len(f.Messages()); got != want {
		t.Fatalf("sent %d messages, want %d, recorded:%s", got, want, f.describe())
	}
}

// AssertQueuedCount fails if the number of queued messages differs from want.
func AssertQueuedCount(t testing.TB, f *Fake, want int) {
	t.Helper()
	if got := len(f.Queued()); got != want {
		t.Fatalf("queued %d messages, want %d, recorded:%s", got, want, f.describe())
	}
}

// AssertNothingSent fails if any message was sent or queued.
func AssertNothingSent(t testing.TB, f *Fake) {
	t.Helper()
	AssertSentCount(t, f, 0)
	AssertQueuedCount(t, f, 0)
}

// Run checks the delivery and cancellation contract of a transport. It sends one message.
func Run(t *testing.T, tr sms.Transport) {
	t.Helper()
	msg := sms.Message{ID: uuid.NewV7().String(), From: "+15555550100", To: "+15555550123", Text: "Hello"}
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

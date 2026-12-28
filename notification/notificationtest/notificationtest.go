// Package notificationtest records notifications in tests instead of sending or queuing them:
//
//	opts, sent := notificationtest.Isolate(bootstrap.Options())
//	c := origotest.New(t, opts)
//	c.HTTP("POST /invoices/1/pay").OK()
//	notificationtest.AssertSentTo(t, sent, &user, func(n notifications.InvoicePaid) bool { return n.Invoice.ID == 1 })
//
// Messages are built and checked as for a real delivery, so an invalid one still fails: mail
// needs a From address. No message leaves the test, and it needs neither a database nor a
// worker. One with ShouldQueue is recorded as queued: see AssertQueued.
package notificationtest

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/notification"
	"github.com/go-origo/origo/notification/internal/seam"
)

// Recorded is a delivery: one notification to one user on one channel.
type Recorded struct {
	notification.Delivery
	// User and Notification are the values given to Send.
	User         any
	Notification any
	// To is the address of the user on the channel.
	To any
	// Message is that of the channel, such as a slack.Message, or a mail.Queued for "mail".
	Message any
}

// Fake records the notifications of an app.
type Fake struct {
	mu           sync.Mutex
	sent, queued []Recorded
	next         error
}

// Isolate records the notifications of the app on every channel, after its own Configure.
func Isolate[S any](o origo.Options[S]) (origo.Options[S], *Fake) {
	f := &Fake{}
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		seam.Set(origo.Section[notification.Config](cfg), &seam.Fake{Send: f.send, Queue: f.queue})
	}
	return o, f
}

func recorded(i seam.Item) Recorded {
	return Recorded{i.Delivery.(notification.Delivery), i.User, i.Notification, i.To, i.Message}
}

func (f *Fake) send(ctx context.Context, i seam.Item) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.next; err != nil {
		f.next = nil
		return err
	}
	f.sent = append(f.sent, recorded(i))
	return nil
}

func (f *Fake) queue(_ context.Context, i seam.Item) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queued = append(f.queued, recorded(i))
	return nil
}

// Sent returns the deliveries sent at once, in order, without the queued ones.
func (f *Fake) Sent() []Recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

// Queued returns the queued deliveries, in order.
func (f *Fake) Queued() []Recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.queued)
}

// Reset forgets the recorded deliveries and the error of FailNext.
func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent, f.queued, f.next = nil, nil, nil
}

// FailNext makes the next delivery that is not queued fail with err, without recording it.
func (f *Fake) FailNext(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next = err
}

func contains[N any](records []Recorded, on func(Recorded) bool, match []func(N) bool) bool {
	return slices.ContainsFunc(records, func(r Recorded) bool {
		n, ok := r.Notification.(N)
		return ok && on(r) && !slices.ContainsFunc(match, func(m func(N) bool) bool { return !m(n) })
	})
}

// describe lists what f recorded, for the failure of an assertion.
func (f *Fake) describe() string {
	var b strings.Builder
	list := func(how string, records []Recorded) {
		for _, r := range records {
			fmt.Fprintf(&b, "\n  %s: %T to %T %s on %s", how, r.Notification, r.User, r.Recipient, r.Channel)
		}
	}
	list("sent", f.Sent())
	list("queued", f.Queued())
	if b.Len() == 0 {
		return " nothing"
	}
	return b.String()
}

func anywhere(Recorded) bool { return true }

func to(user any) func(Recorded) bool {
	return func(r Recorded) bool {
		if k, ok := user.(notification.Notifiable); ok {
			if key := k.NotificationKey(); key != "" {
				return r.Recipient == key
			}
		}
		return reflect.DeepEqual(r.User, user)
	}
}

func assertSent[N any](t testing.TB, f *Fake, on func(Recorded) bool, where string, match []func(N) bool) {
	t.Helper()
	switch {
	case contains(f.Sent(), on, match):
	case contains(f.Queued(), on, match):
		t.Fatalf("the %v was queued%s, not sent: use AssertQueued", reflect.TypeFor[N](), where)
	default:
		t.Fatalf("no matching %v was sent%s, recorded:%s", reflect.TypeFor[N](), where, f.describe())
	}
}

// AssertSent fails unless an N that every match accepts was sent, to anyone on any channel. A
// queued one does not count: see AssertQueued.
func AssertSent[N any](t testing.TB, f *Fake, match ...func(N) bool) {
	t.Helper()
	assertSent(t, f, anywhere, "", match)
}

// AssertSentTo fails unless an N that every match accepts was sent to user: to the same
// NotificationKey or, without one, to an equal value.
func AssertSentTo[N any](t testing.TB, f *Fake, user any, match ...func(N) bool) {
	t.Helper()
	assertSent(t, f, to(user), fmt.Sprintf(" to this %T", user), match)
}

// AssertSentOn fails unless an N that every match accepts was sent on the named channel.
func AssertSentOn[N any](t testing.TB, f *Fake, channel string, match ...func(N) bool) {
	t.Helper()
	assertSent(t, f, func(r Recorded) bool { return r.Channel == channel }, " on "+channel, match)
}

// AssertNotSent fails if an N that every match accepts was sent or queued.
func AssertNotSent[N any](t testing.TB, f *Fake, match ...func(N) bool) {
	t.Helper()
	if contains(f.Sent(), anywhere, match) || contains(f.Queued(), anywhere, match) {
		t.Fatalf("a matching %v was sent or queued, recorded:%s", reflect.TypeFor[N](), f.describe())
	}
}

func assertQueued[N any](t testing.TB, f *Fake, on func(Recorded) bool, where string, match []func(N) bool) {
	t.Helper()
	switch {
	case contains(f.Queued(), on, match):
	case contains(f.Sent(), on, match):
		t.Fatalf("the %v was sent%s, not queued: use AssertSent", reflect.TypeFor[N](), where)
	default:
		t.Fatalf("no matching %v was queued%s, recorded:%s", reflect.TypeFor[N](), where, f.describe())
	}
}

// AssertQueued fails unless an N that every match accepts was queued, to anyone on any
// channel.
func AssertQueued[N any](t testing.TB, f *Fake, match ...func(N) bool) {
	t.Helper()
	assertQueued(t, f, anywhere, "", match)
}

// AssertQueuedTo is AssertSentTo for a queued notification.
func AssertQueuedTo[N any](t testing.TB, f *Fake, user any, match ...func(N) bool) {
	t.Helper()
	assertQueued(t, f, to(user), fmt.Sprintf(" to this %T", user), match)
}

// AssertSentCount fails unless want deliveries were sent: one for each user and channel.
func AssertSentCount(t testing.TB, f *Fake, want int) {
	t.Helper()
	if got := len(f.Sent()); got != want {
		t.Fatalf("%d deliveries were sent, want %d, recorded:%s", got, want, f.describe())
	}
}

// AssertQueuedCount fails unless want deliveries were queued: one for each user and channel.
func AssertQueuedCount(t testing.TB, f *Fake, want int) {
	t.Helper()
	if got := len(f.Queued()); got != want {
		t.Fatalf("%d deliveries were queued, want %d, recorded:%s", got, want, f.describe())
	}
}

// AssertNothingSent fails if anything was sent or queued.
func AssertNothingSent(t testing.TB, f *Fake) {
	t.Helper()
	AssertSentCount(t, f, 0)
	AssertQueuedCount(t, f, 0)
}

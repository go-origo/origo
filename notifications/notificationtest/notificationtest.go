// Package notificationtest records notifications in tests instead of sending them:
//
//	opts, sent := notificationtest.Isolate(bootstrap.Options())
//	c := origotest.New(t, opts)
//	c.HTTP("POST /invoices/1/pay").OK()
//	notificationtest.AssertSentTo(t, sent, user, func(n InvoicePaid) bool { return n.Invoice.ID == 1 })
//
// Messages are built and checked as for a real delivery, so a missing route or an invalid
// message still fails: the mail channel needs a From address. Those that
// notifications.Queued returns are recorded when notifications.Deliver runs, such as from
// queuetest's Drain.
package notificationtest

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/notifications"
	"github.com/go-origo/origo/notifications/internal/seam"
)

// Recorded is a delivery.
type Recorded struct {
	notifications.Delivery
	// Notifiable and Notification are the values given to Send or Queued. They are nil
	// for a Queued of another app or process.
	Notifiable   any
	Notification notifications.Notification
	// Message is what the channel would send: a mail.Queued for ChannelMail, or the queued
	// jsontext.Value for a queued QueueableChannel. It is nil for direct Send on one of
	// Config.Channels.
	Message any
	// At is the time of the app's clock.
	At time.Time
}

type source struct {
	notifiable   any
	notification notifications.Notification
}

// Fake records the notifications of an app.
type Fake struct {
	mu     sync.Mutex
	sent   []Recorded
	queued map[string]source
	next   error
}

// Isolate records the notifications of the app on every channel instead of sending them,
// after its own Configure.
func Isolate[S any](o origo.Options[S]) (origo.Options[S], *Fake) {
	f := &Fake{queued: map[string]source{}}
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		seam.Set(origo.Section[notifications.Config](cfg), &seam.Fake{Prepared: f.prepared, Deliver: f.deliver})
	}
	return o, f
}

func (f *Fake) prepared(id string, notifiable, n any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queued[id] = source{notifiable, n.(notifications.Notification)}
}

func (f *Fake) deliver(ctx context.Context, d, message, notifiable, n any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r := Recorded{Delivery: d.(notifications.Delivery), Message: message, Notifiable: notifiable, At: core.Now(ctx)}
	r.Notification, _ = n.(notifications.Notification)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.next; err != nil {
		f.next = nil
		return err
	}
	if src, ok := f.queued[r.ID]; ok && r.Notification == nil {
		r.Notifiable, r.Notification = src.notifiable, src.notification
	}
	f.sent = append(f.sent, r)
	return nil
}

// Sent returns the recorded deliveries, in order.
func (f *Fake) Sent() []Recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

// Reset forgets the recorded deliveries and the error of FailNext.
func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent, f.next = nil, nil
}

// FailNext makes the next delivery fail with err, without recording it.
func (f *Fake) FailNext(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next = err
}

func count[N notifications.Notification](f *Fake, on func(Recorded) bool, match []func(N) bool) int {
	c := 0
	for _, r := range f.Sent() {
		n, ok := r.Notification.(N)
		if ok && on(r) && !slices.ContainsFunc(match, func(m func(N) bool) bool { return !m(n) }) {
			c++
		}
	}
	return c
}

func anywhere(Recorded) bool { return true }

// AssertSent fails unless an N that every match accepts was sent, to anyone on any channel.
func AssertSent[N notifications.Notification](t testing.TB, f *Fake, match ...func(N) bool) {
	t.Helper()
	if count(f, anywhere, match) == 0 {
		t.Fatalf("no matching %v was sent", reflect.TypeFor[N]())
	}
}

// AssertSentTo fails unless an N that every match accepts was sent to notifiable: to the
// same NotificationKey or, without one, to an equal value.
func AssertSentTo[N notifications.Notification](t testing.TB, f *Fake, notifiable any, match ...func(N) bool) {
	t.Helper()
	to := func(r Recorded) bool {
		if k, ok := notifiable.(notifications.Notifiable); ok {
			if key := k.NotificationKey(); key != "" {
				return r.Recipient == key
			}
		}
		return reflect.DeepEqual(r.Notifiable, notifiable)
	}
	if count(f, to, match) == 0 {
		t.Fatalf("no matching %v was sent to this %T", reflect.TypeFor[N](), notifiable)
	}
}

// AssertSentOn fails unless an N that every match accepts was sent on channel.
func AssertSentOn[N notifications.Notification](t testing.TB, f *Fake, channel string, match ...func(N) bool) {
	t.Helper()
	if count(f, func(r Recorded) bool { return r.Channel == channel }, match) == 0 {
		t.Fatalf("no matching %v was sent on %s", reflect.TypeFor[N](), channel)
	}
}

// AssertNotSent fails if an N that every match accepts was sent.
func AssertNotSent[N notifications.Notification](t testing.TB, f *Fake, match ...func(N) bool) {
	t.Helper()
	if n := count(f, anywhere, match); n > 0 {
		t.Fatalf("a matching %v was sent %d times", reflect.TypeFor[N](), n)
	}
}

// AssertCount fails unless there were want deliveries in all: one for each recipient and
// channel.
func AssertCount(t testing.TB, f *Fake, want int) {
	t.Helper()
	if got := len(f.Sent()); got != want {
		t.Fatalf("%d notifications were sent, want %d", got, want)
	}
}

// AssertNothingSent fails if anything was sent.
func AssertNothingSent(t testing.TB, f *Fake) {
	t.Helper()
	AssertCount(t, f, 0)
}

// Run checks the contract of a channel for notifications.Config.Channels. It sends n,
// which the channel must support, to notifiable: once, and once more when the channel is a
// notifications.QueueableChannel.
func Run(t *testing.T, c notifications.Channel, notifiable any, n notifications.Notification) {
	t.Helper()
	const name = "contract"
	var cmd *core.Command[core.NoInput, core.NoOutput]
	var body func(context.Context)
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(nil),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[notifications.Config](cfg).Channels = map[string]notifications.Channel{name: c}
		},
		Routes: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				body(ctx)
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close(context.WithoutCancel(t.Context())) })
	run := func(name string, f func(*testing.T, context.Context)) {
		t.Run(name, func(t *testing.T) {
			body = func(ctx context.Context) { f(t, ctx) }
			if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
				t.Fatal(err)
			}
		})
	}
	run("Send", func(t *testing.T, ctx context.Context) {
		if err := c.Send(ctx, notifiable, n); err != nil {
			t.Error(err)
		}
	})
	run("Canceled", func(t *testing.T, ctx context.Context) {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := c.Send(ctx, notifiable, n); err == nil {
			t.Error("a canceled Send succeeded")
		}
	})
	run("Unsupported", func(t *testing.T, ctx context.Context) {
		if err := c.Send(ctx, notifiable, bare{}); err == nil {
			t.Error("Send accepted a notification without the method of the channel")
		}
	})
	if _, ok := c.(notifications.QueueableChannel); !ok {
		return
	}
	run("Queued", func(t *testing.T, ctx context.Context) {
		jobs, err := notifications.To(notifiable).Via(name).Queued(ctx, n)
		if err != nil {
			t.Error(err)
			return
		}
		for _, job := range jobs {
			if _, err := notifications.Deliver(ctx, job); err != nil {
				t.Error(err)
			}
		}
	})
}

// bare has no method of any channel.
type bare struct{}

func (bare) Type() string                      { return "notificationtest.bare" }
func (bare) Via(context.Context, any) []string { return nil }

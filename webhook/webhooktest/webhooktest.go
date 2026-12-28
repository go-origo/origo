// Package webhooktest tests an app that sends webhooks. Isolate records the events in
// memory, without a database, a worker or a network:
//
//	opts, hooks := webhooktest.Isolate(bootstrap.Options())
//	c := origotest.New(t, opts)
//	c.HTTP("POST /orders/42/pay").OK()
//	webhooktest.AssertSent(t, hooks, orders.Paid, func(owner string, d orders.PaidData) bool {
//		return d.OrderID == 42
//	})
//
// NewReceiver is the server of a customer, for a test of the deliveries themselves.
package webhooktest

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/webhook"
	"github.com/go-origo/origo/webhook/internal/seam"
)

// Sent is a recorded event.
type Sent struct {
	Owner string
	Event string
	// Data is the value given to webhook.Event.Send.
	Data any
}

// Fake records the events of an app.
type Fake struct {
	mu   sync.Mutex
	sent []Sent
}

// Isolate records what the app sends instead of storing and delivering it, after its own
// Configure, whether or not the owner has an endpoint. An event sent in a transaction is
// recorded once it commits. The app needs neither the queue nor HASH_KEY to start. The
// functions for endpoints still need both a database and HASH_KEY, and take each host name
// for one on the public internet, without looking it up.
func Isolate[S any](o origo.Options[S]) (origo.Options[S], *Fake) {
	f := &Fake{}
	hooks := &seam.Fake{Record: f.record, Lookup: func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.AddrFrom4([4]byte{1, 1, 1, 1})}, nil
	}}
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		seam.Set(origo.Section[webhook.Config](cfg), hooks)
	}
	return o, f
}

func (f *Fake) record(_ context.Context, owner, event string, data any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, Sent{owner, event, data})
	return nil
}

// Sent returns the recorded events, in order.
func (f *Fake) Sent() []Sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

// Reset forgets the recorded events.
func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = nil
}

func count[T any](f *Fake, event webhook.Event[T], match []func(string, T) bool) int {
	n := 0
	for _, s := range f.Sent() {
		data, ok := s.Data.(T)
		if ok && s.Event == event.Name() && !slices.ContainsFunc(match, func(m func(string, T) bool) bool { return !m(s.Owner, data) }) {
			n++
		}
	}
	return n
}

// AssertSent fails unless event was sent with an owner and data that every match accepts.
func AssertSent[T any](t testing.TB, f *Fake, event webhook.Event[T], match ...func(owner string, data T) bool) {
	t.Helper()
	if count(f, event, match) == 0 {
		t.Fatalf("no matching webhook %q was sent", event.Name())
	}
}

// AssertNotSent fails if event was sent with an owner and data that every match accepts.
func AssertNotSent[T any](t testing.TB, f *Fake, event webhook.Event[T], match ...func(owner string, data T) bool) {
	t.Helper()
	if count(f, event, match) > 0 {
		t.Fatalf("unexpected webhook %q was sent", event.Name())
	}
}

// AssertSentCount fails unless want events were sent.
func AssertSentCount(t testing.TB, f *Fake, want int) {
	t.Helper()
	if got := len(f.Sent()); got != want {
		t.Fatalf("sent %d webhooks, want %d", got, want)
	}
}

// AssertNothingSent fails if any event was sent.
func AssertNothingSent(t testing.TB, f *Fake) {
	t.Helper()
	AssertSentCount(t, f, 0)
}

// Receiver is the server of a customer on this machine: the app needs
// WEBHOOK_ALLOW_PRIVATE=true to reach it. A message without a valid signature fails the test
// and gets the status 401.
//
//	r := webhooktest.NewReceiver(t, 500, 200)
//	_, secret, err := webhook.CreateEndpoint(ctx, "team:1", webhook.NewEndpoint{URL: r.URL, Events: ...})
//	r.Secret(secret)
type Receiver struct {
	URL string

	mu       sync.Mutex
	secret   string
	statuses []int
	received []Received
}

// Received is a message that a Receiver verified.
type Received struct {
	// ID is the webhook-id header, the same in each attempt.
	ID     string
	Header http.Header
	Body   []byte
}

// NewReceiver starts a Receiver, until the end of the test, that answers with each of
// statuses in turn and then repeats the last one: 200 when there is none.
func NewReceiver(t testing.TB, statuses ...int) *Receiver {
	t.Helper()
	if len(statuses) == 0 {
		statuses = []int{http.StatusOK}
	}
	r := &Receiver{statuses: slices.Clone(statuses)}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return // the sender gave up
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if err := webhook.Verify(r.secret, req.Header, body); err != nil {
			t.Errorf("webhooktest: a message that does not verify: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		r.received = append(r.received, Received{req.Header.Get("webhook-id"), req.Header.Clone(), body})
		w.WriteHeader(r.statuses[0])
		if len(r.statuses) > 1 {
			r.statuses = r.statuses[1:]
		}
	}))
	t.Cleanup(s.Close)
	r.URL = s.URL
	return r
}

// Secret sets the secret that the messages must be signed with.
func (r *Receiver) Secret(secret string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.secret = secret
}

// Received returns the messages that arrived, in order, whatever their answer was.
func (r *Receiver) Received() []Received {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.received)
}

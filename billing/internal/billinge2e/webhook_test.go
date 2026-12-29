package billinge2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/billing"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	origotest "github.com/go-origo/origo/testing"

	"github.com/go-origo/origo/billing/internal/billinge2e"
)

// stub is a real driver whose answers the test decides. Its webhooks are billing.Event as JSON
// with the header X-Signature: valid.
type stub struct {
	mu      sync.Mutex
	created int
	updated map[string]billing.Customer // by ID at the provider
	subs    func(ctx context.Context) ([]billing.Subscription, error)
	cancel  func(billing.Subscription)
}

func (s *stub) answer(subs func(context.Context) ([]billing.Subscription, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subs = subs
}

func active(price string) []billing.Subscription {
	return []billing.Subscription{{ID: "sub_1", Status: billing.StatusActive, Prices: []string{price}, CreatedAt: time.Now()}}
}

func (s *stub) CreateCustomer(context.Context, billing.Customer) (string, error) {
	s.mu.Lock()
	s.created++
	id := "cus_" + strconv.Itoa(s.created)
	s.mu.Unlock()
	time.Sleep(10 * time.Millisecond) // for concurrent calls to overlap
	return id, nil
}

func (s *stub) UpdateCustomer(_ context.Context, id string, c billing.Customer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.updated == nil {
		s.updated = map[string]billing.Customer{}
	}
	s.updated[id] = c
	return nil
}

func (*stub) Checkout(_ context.Context, r billing.CheckoutRequest) (billing.Checkout, error) {
	return billing.Checkout{ID: "chk_1", URL: "https://pay.example.com/" + r.CustomerID + "/" + r.Price}, nil
}

func (*stub) Portal(context.Context, string, string) (billing.Portal, error) {
	return billing.Portal{}, billing.ErrUnsupported
}

func (s *stub) Subscriptions(ctx context.Context, _ string) ([]billing.Subscription, error) {
	s.mu.Lock()
	subs := s.subs
	s.mu.Unlock()
	return subs(ctx)
}

func (s *stub) Cancel(_ context.Context, sub billing.Subscription, _ bool) error {
	s.cancel(sub)
	return nil
}

func (*stub) Resume(context.Context, billing.Subscription) error       { return nil }
func (*stub) Swap(context.Context, billing.Subscription, string) error { return nil }
func (*stub) Invoices(context.Context, string) ([]billing.Invoice, error) {
	return nil, billing.ErrUnavailable
}

func (*stub) InvoiceURL(context.Context, string, string) (string, error) {
	return "", billing.ErrUnavailable
}

func (*stub) Webhook(h http.Header, body []byte, _ time.Time) (billing.Event, error) {
	var e billing.Event
	if h.Get("X-Signature") != "valid" {
		return e, errors.New("the signature is not valid")
	}
	err := json.Unmarshal(body, &e)
	e.Payload = body
	return e, err
}

// events are what the listeners of the app received.
type events struct {
	mu        sync.Mutex
	completed []billing.CompletedCheckout
	received  []string
}

func startStub(t *testing.T, vars map[string]string) (*env, *stub, *events) {
	t.Helper()
	p, got := &stub{}, &events{}
	p.answer(func(context.Context) ([]billing.Subscription, error) { return nil, nil })
	o := billinge2e.Options()
	configure, routes := o.Configure, o.Register
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		configure(cfg, env)
		origo.Section[billing.Config](cfg).Drivers = []billing.Driver{{
			Name: "stub", Open: func(string, string) (billing.Provider, error) { return p, nil },
		}}
	}
	o.Register = func(a *billinge2e.App) {
		routes(a)
		a.HTTP("GET /customer").Command(func(ctx context.Context, in billinge2e.SubscribeInput) (string, core.NoErrors) {
			id, err := billing.For(in.User).CustomerID(ctx)
			return id, err
		})
		a.HTTP("GET /invoices").Command(func(ctx context.Context, in billinge2e.SubscribeInput) ([]billing.Invoice, core.NoErrors) {
			list, err := billing.For(in.User).Invoices(ctx)
			return list, err
		})
		a.ON(billing.CheckoutCompleted).Command(func(_ context.Context, in billing.CompletedCheckout) (core.NoOutput, core.NoErrors) {
			got.mu.Lock()
			defer got.mu.Unlock()
			got.completed = append(got.completed, in)
			return core.NoOutput{}, nil
		})
		a.ON(billing.WebhookReceived).Command(func(_ context.Context, in billing.WebhookEvent) (core.NoOutput, core.NoErrors) {
			got.mu.Lock()
			defer got.mu.Unlock()
			got.received = append(got.received, in.ID+" "+in.Type+" "+in.Customer)
			return core.NoOutput{}, nil
		})
	}
	all := map[string]string{
		"BILLING_DRIVER": "stub", "BILLING_WEBHOOK_SECRET": "secret", "BILLING_PRICES": "pro=price_1,pro=price_0,credits=price_2",
		"BILLING_RETURN_URL": "https://app.example.com/billing",
	}
	for k, v := range vars {
		all[k] = v
	}
	return start(t, o, all), p, got
}

func (e *env) send(event billing.Event) *origotest.Result {
	e.t.Helper()
	return e.HTTP("POST /billing/webhook", origotest.JSON(event), origotest.Header("X-Signature", "valid"))
}

func TestWebhookRefusals(t *testing.T) {
	c, p, got := startStub(t, nil)
	c.HTTP("GET /customer", as(ana)).OK()
	c.HTTP("POST /billing/webhook", origotest.JSON(billing.Event{ID: "evt_1"})).Status(400)
	c.HTTP("POST /billing/webhook", origotest.Body([]byte("{")), origotest.Header("X-Signature", "valid")).Status(400)
	c.HTTP("POST /billing/webhook", origotest.Body(make([]byte, 1<<20+1)), origotest.Header("X-Signature", "valid")).Status(413)
	c.send(billing.Event{Type: "no ID"}).Status(500)

	p.answer(func(context.Context) ([]billing.Subscription, error) { return active("price_1"), nil })
	c.send(billing.Event{ID: "evt_2", Type: "of another app", CustomerID: "cus_unknown"}).OK()
	if n := c.count("billing_events"); n != 0 || len(got.received) != 0 {
		t.Fatalf("%d events were recorded and %v received", n, got.received)
	}
	c.send(billing.Event{ID: "evt_3", Type: "without a customer"}).OK()
	if want := []string{"evt_3 without a customer "}; !slices.Equal(got.received, want) {
		t.Errorf("the app received %q, want %q", got.received, want)
	}
	c.HTTP("GET /reports", as(ana)).Status(402)
}

// The answer is 200, since the event can be of another app on the same account, but a payment
// that nobody delivers must not pass in silence.
func TestPaidCheckoutOfAnUnknownCustomer(t *testing.T) {
	c, _, got := startStub(t, nil)
	var out bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(before)
	c.send(billing.Event{ID: "evt_1", Type: "updated", CustomerID: "cus_unknown"}).OK()
	if out.Len() != 0 {
		t.Errorf("an event without a payment logged %s", &out)
	}
	c.send(billing.Event{ID: "evt_2", Type: "completed", CustomerID: "cus_unknown", Checkout: &billing.CompletedCheckout{
		ID: "chk_1", Price: "price_1", Reference: "ana@example.com",
	}}).OK()
	for _, want := range []string{"level=WARN", "evt_2", "chk_1", "cus_unknown"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the log lacks %q: %s", want, &out)
		}
	}
	if strings.Contains(out.String(), "ana@example.com") {
		t.Errorf("the log quotes what the app gave the checkout: %s", &out)
	}
	if n := c.count("billing_events"); n != 0 || len(got.completed) != 0 {
		t.Errorf("%d events were recorded and %+v completed", n, got.completed)
	}
}

// The app opens every checkout for a customer, so one without a customer is not its own, and its
// reference can be that of an order of the app.
func TestPaidCheckoutWithoutACustomer(t *testing.T) {
	c, _, got := startStub(t, nil)
	c.send(billing.Event{ID: "evt_1", Type: "completed", Checkout: &billing.CompletedCheckout{ID: "chk_1", Price: "price_2", Reference: "42"}}).OK()
	if n := c.count("billing_events"); n != 0 || len(got.completed) != 0 || len(got.received) != 0 {
		t.Errorf("%d events were recorded, %+v completed and %q received", n, got.completed, got.received)
	}
}

func TestUnavailableProvider(t *testing.T) {
	c, p, got := startStub(t, nil)
	c.HTTP("GET /customer", as(ana)).OK()
	c.HTTP("GET /invoices", as(ana)).Status(503).Code("billing_unavailable")
	event := billing.Event{ID: "evt_1", Type: "updated", CustomerID: "cus_1"}
	p.answer(func(ctx context.Context) ([]billing.Subscription, error) { <-ctx.Done(); return nil, ctx.Err() })
	c.send(event).Status(503)
	p.answer(func(context.Context) ([]billing.Subscription, error) { return nil, errors.New("broken") })
	c.send(event).Status(500)
	if len(got.received) != 0 {
		t.Fatalf("the app received %q", got.received)
	}
	p.answer(func(context.Context) ([]billing.Subscription, error) { return active("price_0"), nil })
	c.send(event).OK() // the provider sends it again
	c.HTTP("GET /reports", as(ana)).OK()
	if len(got.received) != 1 {
		t.Fatalf("the app received %q", got.received)
	}
}

// Shuffled, repeated and concurrent events leave the last state, and each reaches the app once.
func TestShuffledAndRepeatedEvents(t *testing.T) {
	c, p, got := startStub(t, nil)
	c.HTTP("GET /customer", as(ana)).OK()
	p.answer(func(context.Context) ([]billing.Subscription, error) { return active("price_1"), nil })
	paid := &billing.CompletedCheckout{ID: "chk_1", Price: "price_1", Subscription: true, Quantity: 1, Total: 900, Currency: "EUR"}
	unique := []billing.Event{
		{ID: "evt_1", Type: "completed", CustomerID: "cus_1", Checkout: paid},
		{ID: "evt_2", Type: "paid", CustomerID: "cus_1", Checkout: paid}, // the same checkout
		{ID: "evt_3", Type: "created", CustomerID: "cus_1"},
		{ID: "evt_4", Type: "updated", CustomerID: "cus_1"},
	}
	all := slices.Concat(unique, unique, unique)
	rand.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	var wg sync.WaitGroup
	for _, e := range all {
		wg.Go(func() { c.send(e).OK() })
	}
	wg.Wait()
	slices.Sort(got.received)
	if want := []string{"evt_1 completed 1", "evt_2 paid 1", "evt_3 created 1", "evt_4 updated 1"}; !slices.Equal(got.received, want) {
		t.Errorf("the app received %q, want %q", got.received, want)
	}
	want := billing.CompletedCheckout{ID: "chk_1", Customer: "1", Price: "pro", Subscription: true, Quantity: 1, Total: 900, Currency: "EUR"}
	if len(got.completed) != 1 || got.completed[0] != want {
		t.Errorf("completed %+v, want %+v once", got.completed, want)
	}
	c.HTTP("GET /reports", as(ana)).OK()
	if n := c.count("billing_subscriptions"); n != 1 {
		t.Errorf("%d subscriptions are stored, want 1", n)
	}
}

// interleave sends first, whose read of the provider answers old only after then ran.
func (e *env) interleave(p *stub, first billing.Event, old []billing.Subscription, then func()) {
	e.t.Helper()
	reading, finish := make(chan struct{}), make(chan struct{})
	p.answer(func(context.Context) ([]billing.Subscription, error) {
		close(reading)
		<-finish
		return old, nil
	})
	var wg sync.WaitGroup
	wg.Go(func() { e.send(first).OK() })
	<-reading
	then()
	close(finish)
	wg.Wait()
}

func TestStaleReadLoses(t *testing.T) {
	for name, second := range map[string]string{"another event": "evt_2", "the same event": "evt_1"} {
		t.Run(name, func(t *testing.T) {
			c, p, got := startStub(t, nil)
			c.HTTP("GET /customer", as(ana)).OK()
			c.interleave(p, billing.Event{ID: "evt_1", Type: "updated", CustomerID: "cus_1"}, active("price_2"), func() {
				p.answer(func(context.Context) ([]billing.Subscription, error) { return active("price_1"), nil })
				c.send(billing.Event{ID: second, Type: "updated", CustomerID: "cus_1"}).OK()
			})
			c.HTTP("GET /reports", as(ana)).OK()
			if want := len(slices.Compact([]string{"evt_1", second})); len(got.received) != want {
				t.Errorf("the app received %q, want %d", got.received, want)
			}
		})
	}
}

// A later read that fails must not make the app drop what an earlier one found.
func TestFailedReadKeepsTheEarlierOne(t *testing.T) {
	c, p, _ := startStub(t, nil)
	c.HTTP("GET /customer", as(ana)).OK()
	c.interleave(p, billing.Event{ID: "evt_1", Type: "updated", CustomerID: "cus_1"}, active("price_1"), func() {
		p.answer(func(context.Context) ([]billing.Subscription, error) { return nil, errors.New("broken") })
		c.run(func(ctx context.Context) error {
			if err := billing.For(ana).Sync(ctx); err == nil {
				t.Error("Sync succeeded")
			}
			return nil
		})
	})
	c.HTTP("GET /reports", as(ana)).OK()
}

func TestSync(t *testing.T) {
	c, p, _ := startStub(t, nil)
	c.run(func(ctx context.Context) error { return billing.For(ana).Sync(ctx) }) // not a customer yet
	c.HTTP("GET /customer", as(ana)).OK()
	p.answer(func(context.Context) ([]billing.Subscription, error) { return active("price_1"), nil })
	c.HTTP("GET /reports", as(ana)).Status(402)
	c.run(func(ctx context.Context) error { return billing.For(ana).Sync(ctx) })
	c.HTTP("GET /reports", as(ana)).OK()
}

// The webhook of a payment can be late or lost: the provider knows of it already.
func TestCheckoutAsksTheProvider(t *testing.T) {
	c, p, _ := startStub(t, nil)
	c.HTTP("POST /subscribe", as(ana)).OK()
	p.answer(func(context.Context) ([]billing.Subscription, error) { return active("price_1"), nil })
	c.HTTP("GET /reports", as(ana)).Status(402)
	c.HTTP("POST /subscribe", as(ana)).Status(409).Code("already_subscribed")
	c.HTTP("GET /reports", as(ana)).OK()

	p.answer(func(context.Context) ([]billing.Subscription, error) { return nil, billing.ErrUnavailable })
	c.HTTP("POST /subscribe", as(ana)).Status(503).Code("billing_unavailable")
	c.run(func(ctx context.Context) error {
		_, err := billing.For(ana).NewSubscription("pro").AllowMultiple().Checkout(ctx)
		return err
	})
}

// A change that the provider made is a success, also when the read after it fails, and the next
// call corrects the app's copy.
func TestChangeWithoutTheReadAfterIt(t *testing.T) {
	c, p, _ := startStub(t, nil)
	c.HTTP("GET /customer", as(ana)).OK()
	canceled := active("price_1")
	canceled[0].EndsAt = new(time.Now().Add(24 * time.Hour))
	p.answer(func(context.Context) ([]billing.Subscription, error) { return active("price_1"), nil })
	p.cancel = func(billing.Subscription) {
		p.answer(func(context.Context) ([]billing.Subscription, error) { return nil, billing.ErrUnavailable })
	}
	c.run(func(ctx context.Context) error { return billing.For(ana).Cancel(ctx) })
	if s := c.subscription(ana); s == nil || s.Canceled() {
		t.Fatalf("the read before the change stored %+v", s)
	}

	p.answer(func(context.Context) ([]billing.Subscription, error) { return canceled, nil })
	c.run(func(ctx context.Context) error {
		if err := billing.For(ana).Cancel(ctx); !errors.Is(err, billing.ErrNoSubscription) {
			t.Errorf("Cancel again = %v, want ErrNoSubscription", err)
		}
		return nil
	})
	if s := c.subscription(ana); !s.OnGracePeriod() {
		t.Errorf("after Cancel again the app has %+v", s)
	}
}

// An incomplete subscription next to the active one has the same price.
func TestCancelNowNextToAnIncomplete(t *testing.T) {
	c, p, _ := startStub(t, nil)
	c.HTTP("GET /customer", as(ana)).OK()
	subs := append(active("price_1"), billing.Subscription{ID: "sub_2", Status: billing.StatusIncomplete, Prices: []string{"price_1"}, CreatedAt: time.Now()})
	p.answer(func(context.Context) ([]billing.Subscription, error) { return subs, nil })
	var canceled []string
	p.cancel = func(s billing.Subscription) { canceled = append(canceled, s.ID) }
	c.run(func(ctx context.Context) error {
		if err := billing.For(ana).CancelNow(ctx, "pro"); err == nil {
			t.Error("CancelNow chose one of two")
		}
		return billing.For(ana).CancelNow(ctx, "sub_1")
	})
	if !slices.Equal(canceled, []string{"sub_1"}) {
		t.Errorf("canceled %q, want sub_1", canceled)
	}
}

func TestOneCustomer(t *testing.T) {
	c, _, _ := startStub(t, nil)
	ids := make([]string, 8)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() { c.HTTP("GET /customer", as(ana)).OK().Decode(&ids[i]) })
	}
	wg.Wait()
	slices.Sort(ids)
	if ids = slices.Compact(ids); len(ids) != 1 || ids[0] == "" {
		t.Errorf("concurrent calls returned the customers %q", ids)
	}
	if n := c.count("billing_customers"); n != 1 {
		t.Errorf("%d customers are stored", n)
	}
}

func TestSyncCustomerDetails(t *testing.T) {
	c, p, _ := startStub(t, nil)
	renamed := ana
	renamed.Email = "new@example.com"
	update := func(ctx context.Context) error { return billing.For(renamed).SyncCustomerDetails(ctx) }
	c.run(update)
	if p.created != 0 || len(p.updated) != 0 {
		t.Errorf("before a checkout %d customers were created and %v updated", p.created, p.updated)
	}
	c.HTTP("GET /customer", as(ana)).OK()
	c.run(update)
	if want := (billing.Customer{ID: "1", Email: "new@example.com", Name: "Ana"}); len(p.updated) != 1 || p.updated["cus_1"] != want {
		t.Errorf("the provider has %v, want %v", p.updated, want)
	}

	fake, _ := startFake(t, nil)
	fake.HTTP("POST /subscribe", as(ana)).OK()
	fake.run(update)
}

func TestRealDriverTakesOnlyKnownPrices(t *testing.T) {
	c, _, _ := startStub(t, nil)
	var out billinge2e.SubscribeOutput
	if c.HTTP("POST /subscribe", as(ana)).OK().Decode(&out); out.URL != "https://pay.example.com/cus_1/price_1" {
		t.Errorf("the checkout is at %q, want the first price of pro", out.URL)
	}
	c.run(func(ctx context.Context) error {
		if _, err := billing.For(ana).NewSubscription("price_1").Checkout(ctx); err == nil || !strings.Contains(err.Error(), "no price named") {
			t.Errorf("Checkout of a price without a name = %v", err)
		}
		return nil
	})

	o := billinge2e.Options()
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		configure(cfg, env)
		origo.Section[billing.Config](cfg).Drivers = []billing.Driver{{
			Name: "stub", Open: func(string, string) (billing.Provider, error) { return &stub{}, nil },
		}}
	}
	o.Env = origo.NewEnv(map[string]string{
		"DATABASE_URL": "sqlite://:memory:", "BILLING_DRIVER": "stub", "BILLING_WEBHOOK_SECRET": "secret",
		"BILLING_RETURN_URL": "https://app.example.com/billing", "BILLING_PRICES": "team=price_2",
	})
	if _, err := origo.New(o); err == nil || !strings.Contains(err.Error(), `BILLING_PRICES has no price named "pro"`) {
		t.Errorf("New with WithSubscription(\"pro\") = %v", err)
	}
}

// A failed transaction leaves the event for the next delivery.
func TestWebhookRollsBack(t *testing.T) {
	c, p, got := startStub(t, nil)
	c.HTTP("GET /customer", as(ana)).OK()
	p.answer(func(context.Context) ([]billing.Subscription, error) {
		return slices.Concat(active("price_1"), active("price_1")), nil // the same ID twice
	})
	event := billing.Event{ID: "evt_1", Type: "updated", CustomerID: "cus_1"}
	c.send(event).Status(500)
	if n := c.count("billing_events"); n != 0 || len(got.received) != 0 {
		t.Fatalf("%d events were recorded and %q received", n, got.received)
	}
	p.answer(func(context.Context) ([]billing.Subscription, error) { return active("price_1"), nil })
	c.send(event).OK()
	c.HTTP("GET /reports", as(ana)).OK()
	c.run(func(ctx context.Context) error {
		n, err := db.Table("billing_customers").Where(db.Eq("synced", db.Col("sync_count"))).Count(ctx)
		if n != 1 {
			t.Error("the last read is not the one stored")
		}
		return err
	})
}

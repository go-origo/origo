// Package billingtest tests apps that use origo/billing, and its drivers.
//
// Isolate gives the app a fake provider that the test controls. What happens there reaches the
// app as in production: a signed webhook to its own route, handled before the call returns.
//
//	o, pay := billingtest.Isolate(bootstrap.Options())
//	c := origotest.New(t, o)
//	c.HTTP("GET /reports", as(user)).Status(402)
//	c.HTTP("POST /subscribe", as(user)).OK()
//	pay.Pay(t, user)
//	c.HTTP("GET /reports", as(user)).OK()
package billingtest

import (
	"bytes"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/billing"
	"github.com/go-origo/origo/internal/channel"
)

// provider is the fake of origo/billing.
type provider interface {
	billing.Provider
	Settle(customerID, checkoutID string, paid bool) error
	Simulate(customerID, subscriptionID, action string) error
}

// Fake is the payment provider of one app.
type Fake struct{ provider provider }

// Isolate replaces the provider of the app after its own configuration, in any APP_ENV.
// BILLING_PRICES and BILLING_RETURN_URL still count.
func Isolate[S any](o origo.Options[S]) (origo.Options[S], *Fake) {
	f := &Fake{billing.NewFake(channel.Key{}).(provider)}
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		c := origo.Section[billing.Config](cfg)
		c.Driver, c.URL = billing.Fake, ""
		c.Drivers = []billing.Driver{{Name: billing.Fake, Open: func(string, string) (billing.Provider, error) { return f.provider, nil }}}
	}
	return o, f
}

func (f *Fake) do(t testing.TB, who billing.Billable, what func(customerID string) error) {
	t.Helper()
	id, err := f.provider.CreateCustomer(t.Context(), who.BillingCustomer())
	if err == nil {
		err = what(id)
	}
	if err != nil {
		t.Fatalf("billingtest: %v", err)
	}
}

func (f *Fake) simulate(t testing.TB, who billing.Billable, action string) {
	t.Helper()
	f.do(t, who, func(id string) error { return f.provider.Simulate(id, "", action) })
}

// Pay pays the last checkout the customer opened.
func (f *Fake) Pay(t testing.TB, who billing.Billable) {
	t.Helper()
	f.do(t, who, func(id string) error { return f.provider.Settle(id, "", true) })
}

// Decline declines the payment of the last checkout the customer opened, which closes it.
func (f *Fake) Decline(t testing.TB, who billing.Billable) {
	t.Helper()
	f.do(t, who, func(id string) error { return f.provider.Settle(id, "", false) })
}

// Renew ends the current period of the customer's newest subscription: it is paid for another
// one, also after FailPayment, or ends if it is canceled. It does not move the app's clock.
func (f *Fake) Renew(t testing.TB, who billing.Billable) {
	t.Helper()
	f.simulate(t, who, "renew")
}

// FailPayment fails the renewal of the customer's newest subscription, which is past due then.
func (f *Fake) FailPayment(t testing.TB, who billing.Billable) {
	t.Helper()
	f.simulate(t, who, "fail")
}

// CancelInPortal cancels the customer's newest subscription at the end of the period, as the
// customer does in the portal.
func (f *Fake) CancelInPortal(t testing.TB, who billing.Billable) {
	t.Helper()
	f.simulate(t, who, "cancel")
}

// EndTrial ends the trial of the customer's newest subscription now, and the first period is
// paid.
func (f *Fake) EndTrial(t testing.TB, who billing.Billable) {
	t.Helper()
	f.simulate(t, who, "end-trial")
}

// Subject is a provider under test.
type Subject struct {
	Provider billing.Provider
	// Price and Other are prices of subscriptions, and Item is one of a payment.
	Price, Other, Item string
	// Pay pays a checkout as the customer does, and returns the webhook that the provider
	// sends because of it.
	Pay func(t testing.TB, c billing.Checkout) (header http.Header, body []byte)
}

// Run checks that a provider keeps the contract of billing.Provider. open returns a new one for
// each test.
func Run(t *testing.T, open func(t *testing.T) Subject) {
	for name, test := range map[string]func(*testing.T, *subject){
		"Unknown": unknown, "Subscription": subscription, "Trial": trial, "Changes": changes,
		"Payment": payment, "Invoices": invoices, "Webhook": webhook,
	} {
		t.Run(name, func(t *testing.T) {
			s := &subject{Subject: open(t)}
			s.customer = s.newCustomer(t, "1")
			test(t, s)
		})
	}
}

type subject struct {
	Subject
	customer string
}

func (s *subject) newCustomer(t *testing.T, id string) string {
	t.Helper()
	customer, err := s.Provider.CreateCustomer(t.Context(), billing.Customer{ID: id, Email: "customer" + id + "@example.com", Name: "Customer " + id})
	if err != nil || customer == "" {
		t.Fatalf("CreateCustomer = %q, %v", customer, err)
	}
	return customer
}

func (s *subject) request() billing.CheckoutRequest {
	return billing.CheckoutRequest{
		CustomerID: s.customer, Price: s.Price, Subscription: true, Quantity: 1,
		SuccessURL: "https://app.example.com/billing?checkout=success",
		CancelURL:  "https://app.example.com/billing?checkout=canceled",
	}
}

// buy opens and pays a checkout, and returns its completion.
func (s *subject) buy(t *testing.T, r billing.CheckoutRequest) *billing.CompletedCheckout {
	t.Helper()
	checkout, err := s.Provider.Checkout(t.Context(), r)
	if err != nil || checkout.ID == "" || checkout.URL == "" {
		t.Fatalf("Checkout = %+v, %v", checkout, err)
	}
	header, body := s.Pay(t, checkout)
	e, err := s.Provider.Webhook(header, body, time.Now())
	if err != nil {
		t.Fatalf("Webhook: %v", err)
	}
	if e.ID == "" || e.Type == "" || e.CustomerID != s.customer || !bytes.Equal(e.Payload, body) {
		t.Fatalf("Webhook = %+v, want an event of %s with its payload", e, s.customer)
	}
	if e.Checkout == nil || e.Checkout.ID != checkout.ID || e.Checkout.Price != r.Price || e.Checkout.Subscription != r.Subscription || e.Checkout.Quantity != r.Quantity || e.Checkout.Reference != r.Reference {
		t.Fatalf("Webhook has the checkout %+v, want %s of %+v", e.Checkout, checkout.ID, r)
	}
	return e.Checkout
}

// only returns the only subscription of the customer.
func (s *subject) only(t *testing.T) billing.Subscription {
	t.Helper()
	subs, err := s.Provider.Subscriptions(t.Context(), s.customer)
	if err != nil || len(subs) != 1 {
		t.Fatalf("Subscriptions = %+v, %v, want one", subs, err)
	}
	return subs[0]
}

func unknown(t *testing.T, s *subject) {
	if subs, err := s.Provider.Subscriptions(t.Context(), s.customer); err != nil || len(subs) != 0 {
		t.Errorf("Subscriptions = %+v, %v, want none", subs, err)
	}
	if subs, err := s.Provider.Subscriptions(t.Context(), "cus_unknown"); err == nil {
		t.Errorf("Subscriptions of an unknown customer = %+v, want an error: the app would delete its copy", subs)
	}
	if list, err := s.Provider.Invoices(t.Context(), "cus_unknown"); err == nil {
		t.Errorf("Invoices of an unknown customer = %+v, want an error", list)
	}
	details := billing.Customer{ID: "1", Email: "new@example.com", Name: "New name"}
	if err := s.Provider.UpdateCustomer(t.Context(), s.customer, details); err != nil {
		t.Errorf("UpdateCustomer = %v", err)
	}
	if err := s.Provider.UpdateCustomer(t.Context(), "cus_unknown", details); err == nil {
		t.Error("UpdateCustomer of an unknown customer succeeded")
	}
	if _, err := s.Provider.InvoiceURL(t.Context(), s.customer, "inv_unknown"); !errors.Is(err, billing.ErrInvoiceNotFound) {
		t.Errorf("InvoiceURL of an unknown invoice = %v, want ErrInvoiceNotFound", err)
	}
	if p, err := s.Provider.Portal(t.Context(), s.customer, "https://app.example.com/billing"); err != nil || p.URL == "" {
		t.Errorf("Portal = %+v, %v", p, err)
	}
}

func subscription(t *testing.T, s *subject) {
	if done := s.buy(t, s.request()); done.Total <= 0 || !currency(done.Currency) {
		t.Errorf("the checkout is %d %q, want an amount in an ISO 4217 currency", done.Total, done.Currency)
	}
	sub := s.only(t)
	if sub.ID == "" || sub.Status != billing.StatusActive || !slices.Equal(sub.Prices, []string{s.Price}) || sub.EndsAt != nil || sub.CreatedAt.IsZero() {
		t.Errorf("the subscription is %+v, want an active one to %s", sub, s.Price)
	}
}

func trial(t *testing.T, s *subject) {
	r := s.request()
	r.TrialDays = 14
	if _, err := s.Provider.Checkout(t.Context(), r); errors.Is(err, billing.ErrUnsupported) {
		t.Skip("the provider has no trial of the checkout")
	}
	if done := s.buy(t, r); done.Total != 0 {
		t.Errorf("the checkout of a trial cost %d", done.Total)
	}
	if sub := s.only(t); sub.Status != billing.StatusTrialing || sub.TrialEndsAt == nil || time.Until(*sub.TrialEndsAt).Round(24*time.Hour) != 14*24*time.Hour {
		t.Errorf("the subscription is %+v, want a trial of 14 days", sub)
	}
}

func changes(t *testing.T, s *subject) {
	s.buy(t, s.request())
	ctx := t.Context()
	must := func(err error) billing.Subscription {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return s.only(t)
	}
	sub := must(s.Provider.Cancel(ctx, s.only(t), false))
	if !sub.OnGracePeriod() || sub.Ended() {
		t.Errorf("after Cancel the subscription is %+v, want one that ends later", sub)
	}
	if sub = must(s.Provider.Resume(ctx, sub)); sub.Canceled() {
		t.Errorf("after Resume the subscription is %+v", sub)
	}
	must(s.Provider.Cancel(ctx, sub, false))
	if sub = must(s.Provider.Swap(ctx, sub, s.Other)); !slices.Equal(sub.Prices, []string{s.Other}) || sub.Canceled() {
		t.Errorf("after Swap the subscription is %+v, want one to %s that renews", sub, s.Other)
	}
	if sub = must(s.Provider.Cancel(ctx, sub, true)); sub.Status != billing.StatusCanceled || !sub.Ended() {
		t.Errorf("after an immediate Cancel the subscription is %+v", sub)
	}
}

func payment(t *testing.T, s *subject) {
	r := s.request()
	r.Subscription, r.Price, r.Quantity, r.Reference = false, s.Item, 3, "order-7"
	if done := s.buy(t, r); done.Total <= 0 {
		t.Errorf("the payment is %+v, want an amount", done)
	}
	if subs, err := s.Provider.Subscriptions(t.Context(), s.customer); err != nil || len(subs) != 0 {
		t.Errorf("Subscriptions = %+v, %v after a payment", subs, err)
	}
}

func invoices(t *testing.T, s *subject) {
	s.buy(t, s.request())
	list, err := s.Provider.Invoices(t.Context(), s.customer)
	if err != nil || len(list) != 1 {
		t.Fatalf("Invoices = %+v, %v, want one", list, err)
	}
	i := list[0]
	if i.ID == "" || !i.Paid || i.Total <= 0 || !currency(i.Currency) || i.CreatedAt.IsZero() {
		t.Errorf("the invoice is %+v", i)
	}
	if u, err := s.Provider.InvoiceURL(t.Context(), s.customer, i.ID); err != nil || u == "" {
		t.Errorf("InvoiceURL = %q, %v", u, err)
	}
	other := s.newCustomer(t, "2")
	if u, err := s.Provider.InvoiceURL(t.Context(), other, i.ID); u != "" || !errors.Is(err, billing.ErrInvoiceNotFound) {
		t.Errorf("InvoiceURL for another customer = %q, %v, want ErrInvoiceNotFound", u, err)
	}
}

func webhook(t *testing.T, s *subject) {
	checkout, err := s.Provider.Checkout(t.Context(), s.request())
	if err != nil {
		t.Fatal(err)
	}
	header, body := s.Pay(t, checkout)
	now := time.Now()
	forged := []byte(strings.Replace(string(body), checkout.ID, "forged", 1))
	for name, err := range map[string]error{
		"changed body": second(s.Provider.Webhook(header, forged, now)),
		"no signature": second(s.Provider.Webhook(http.Header{}, body, now)),
		"empty":        second(s.Provider.Webhook(header, nil, now)),
		"old":          second(s.Provider.Webhook(header, body, now.Add(time.Hour))),
	} {
		if err == nil {
			t.Errorf("%s: Webhook accepted it", name)
		}
	}
}

func second(_ billing.Event, err error) error { return err }

func currency(s string) bool { return len(s) == 3 && s == strings.ToUpper(s) }

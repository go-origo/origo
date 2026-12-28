package stripe

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/billing"
)

// TestLive runs against a test account of Stripe with the key in ORIGO_TEST_STRIPE_KEY. It
// leaves two archived prices there.
func TestLive(t *testing.T) {
	key := os.Getenv("ORIGO_TEST_STRIPE_KEY")
	if key == "" {
		t.Skip("ORIGO_TEST_STRIPE_KEY is not set")
	}
	if !strings.Contains(key, "_test_") {
		t.Fatal("ORIGO_TEST_STRIPE_KEY is not a test key: this test creates subscriptions")
	}
	p, err := newProvider("stripe://"+key, "whsec_123")
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	create := func(path string, form url.Values) string {
		t.Helper()
		var out struct {
			ID string `json:"id"`
		}
		if err := p.post(ctx, path, form, &out); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return out.ID
	}
	price := func(name, amount string) string {
		t.Helper()
		id := create("/v1/prices", url.Values{
			"product_data[name]": {name}, "unit_amount": {amount}, "currency": {"eur"}, "recurring[interval]": {"month"},
		})
		t.Cleanup(func() { // t.Context is canceled by now
			if err := p.post(context.WithoutCancel(ctx), "/v1/prices/"+id, url.Values{"active": {"false"}}, nil); err != nil {
				t.Error(err)
			}
		})
		return id
	}
	pro, team := price("origo test pro", "900"), price("origo test team", "1900")
	customer, err := p.CreateCustomer(ctx, billing.Customer{ID: "1", Email: "customer@example.com", Name: "origo test"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := p.do(ctx, http.MethodDelete, "/v1/customers/"+customer, nil, nil); err != nil {
			t.Error(err)
		}
		if subs, err := p.Subscriptions(ctx, customer); err != nil || slices.ContainsFunc(subs, func(s billing.Subscription) bool { return !s.Ended() }) {
			t.Errorf("Subscriptions of a deleted customer = %+v, %v", subs, err)
		}
		if _, err := p.Invoices(ctx, customer); err != nil {
			t.Errorf("Invoices of a deleted customer: %v", err)
		}
	}()

	if err := p.UpdateCustomer(ctx, customer, billing.Customer{ID: "1", Name: "origo test, updated"}); err != nil {
		t.Errorf("UpdateCustomer: %v", err)
	}
	if err := p.UpdateCustomer(ctx, "cus_unknown", billing.Customer{ID: "1"}); err == nil || !strings.Contains(err.Error(), unknownCustomer) {
		t.Errorf("UpdateCustomer of an unknown customer = %v", err)
	}

	r := request(customer)
	r.Price, r.TrialDays, r.Extra = pro, 14, []billing.Extra{Param("allow_promotion_codes", "true")}
	if c, err := p.Checkout(ctx, r); err != nil || c.URL == "" {
		t.Errorf("Checkout = %+v, %v", c, err)
	}
	for name, err := range map[string]error{
		"Subscriptions": second(p.Subscriptions(ctx, "cus_unknown")), "Invoices": second(p.Invoices(ctx, "cus_unknown")),
	} {
		if !noCustomer(err) {
			t.Errorf("%s of an unknown customer = %v", name, err)
		}
	}

	// Only a browser can pay a checkout.
	card := create("/v1/payment_methods/pm_card_visa/attach", url.Values{"customer": {customer}})
	create("/v1/subscriptions", url.Values{"customer": {customer}, "items[0][price]": {pro}, "default_payment_method": {card}})
	sub := only(t, p, customer)
	if sub.Status != billing.StatusActive || !slices.Equal(sub.Prices, []string{pro}) || sub.Canceled() {
		t.Fatalf("the subscription is %+v", sub)
	}
	check := func(what string, err error, ok func(billing.Subscription) bool) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if sub = only(t, p, customer); !ok(sub) {
			t.Errorf("after %s the subscription is %+v", what, sub)
		}
	}
	check("Cancel", p.Cancel(ctx, sub, false), billing.Subscription.OnGracePeriod)
	check("Resume", p.Resume(ctx, sub), func(s billing.Subscription) bool { return !s.Canceled() })
	check("a cancellation as in the portal",
		p.post(ctx, subscriptionPath(sub.ID), url.Values{"cancel_at": {"max_period_end"}}, nil), billing.Subscription.OnGracePeriod)
	check("Swap", p.Swap(ctx, sub, team), func(s billing.Subscription) bool {
		return slices.Equal(s.Prices, []string{team}) && !s.Canceled()
	})
	check("Cancel now", p.Cancel(ctx, sub, true), billing.Subscription.Ended)

	invoices, err := p.Invoices(ctx, customer)
	if err != nil || len(invoices) == 0 || time.Since(invoices[0].CreatedAt) > time.Hour {
		t.Fatalf("Invoices = %+v, %v", invoices, err)
	}
	if u, err := p.InvoiceURL(ctx, customer, invoices[0].ID); err != nil || u == "" {
		t.Errorf("InvoiceURL = %q, %v", u, err)
	}
	if _, err := p.InvoiceURL(ctx, customer, "in_unknown"); !errors.Is(err, billing.ErrInvoiceNotFound) {
		t.Errorf("InvoiceURL of an unknown invoice = %v", err)
	}

	p.key = "sk_test_unknown"
	if e, ok := errors.AsType[*APIError](second(p.Invoices(ctx, customer))); !ok || e.Status != http.StatusUnauthorized || e.RequestID == "" {
		t.Errorf("a call with an unknown key = %+v, want a 401", e)
	}
	p.key = key
}

package billinge2e_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/billing"
	"github.com/go-origo/origo/billing/internal/stripetest"
	"github.com/go-origo/origo/billing/stripe"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	origotest "github.com/go-origo/origo/testing"

	"github.com/go-origo/origo/billing/internal/billinge2e"
)

// toServer sends the calls of the driver to an API of the test.
type toServer struct {
	api  *url.URL
	next http.RoundTripper
}

func (r toServer) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "api.stripe.com" {
		req = req.Clone(req.Context())
		req.URL.Scheme, req.URL.Host, req.Host = r.api.Scheme, r.api.Host, r.api.Host
	}
	return r.next.RoundTrip(req)
}

// startStripe runs the app with the Stripe driver, which only the bootstrap and the environment
// know of.
func startStripe(t *testing.T) (*env, *stripetest.Server, *[]billing.CompletedCheckout) {
	t.Helper()
	api := stripetest.New(t)
	u, err := url.Parse(api.URL)
	if err != nil {
		t.Fatal(err)
	}
	before := http.DefaultTransport
	http.DefaultTransport = toServer{u, before}
	t.Cleanup(func() { http.DefaultTransport = before })

	completed := &[]billing.CompletedCheckout{}
	o := billinge2e.Options()
	configure, routes := o.Configure, o.Register
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		configure(cfg, env)
		origo.Section[billing.Config](cfg).Drivers = []billing.Driver{stripe.Driver}
	}
	o.Register = func(a *billinge2e.App) {
		routes(a)
		a.WithAuth().HTTP("POST /change").Command(func(ctx context.Context, in billinge2e.SubscribeInput) (core.NoOutput, core.NoErrors) {
			err := billing.For(in.User).Swap(ctx, "team")
			return core.NoOutput{}, err
		})
		a.ON(billing.CheckoutCompleted).Command(func(_ context.Context, in billing.CompletedCheckout) (core.NoOutput, core.NoErrors) {
			*completed = append(*completed, in)
			return core.NoOutput{}, nil
		})
	}
	return start(t, o, map[string]string{
		"APP_ENV": "production", "BILLING_DRIVER": "stripe", "BILLING_URL": "stripe://" + stripetest.Key,
		"BILLING_WEBHOOK_SECRET": stripetest.Secret, "BILLING_RETURN_URL": "https://app.example.com/billing",
		"BILLING_PRICES": "pro=price_1Pro,team=price_1Team,credits=price_1Credits",
	}), api, completed
}

func (e *env) webhook(header http.Header, body []byte) *origotest.Result {
	e.t.Helper()
	return e.HTTP("POST /billing/webhook", origotest.Body(body), origotest.Header("Stripe-Signature", header.Get("Stripe-Signature")))
}

// checkoutID returns the checkout session at a URL.
func checkoutID(url string) string { return url[strings.LastIndex(url, "/")+1:] }

func TestStripe(t *testing.T) {
	c, api, completed := startStripe(t)
	var out billinge2e.SubscribeOutput
	c.HTTP("POST /subscribe", as(ana)).OK().Decode(&out)
	header, body := api.Pay(checkoutID(out.URL))
	c.webhook(http.Header{}, body).Status(400)
	c.HTTP("GET /reports", as(ana)).Status(402)
	c.webhook(header, body).OK()
	c.webhook(header, body).OK()
	c.HTTP("GET /reports", as(ana)).OK()
	c.HTTP("GET /plan", as(ana)).OK().JSON("trial", true).JSON("pro", true)
	c.HTTP("GET /reports", as(bob)).Status(402)

	sub := c.subscription(ana)
	c.run(func(ctx context.Context) error { return billing.For(ana).Cancel(ctx) })
	if s := c.subscription(ana); !s.OnGracePeriod() {
		t.Errorf("after Cancel the subscription is %+v", s)
	}
	c.run(func(ctx context.Context) error { return billing.For(ana).Resume(ctx) })
	api.DeclineCards()
	c.HTTP("POST /change", as(ana)).Status(409).Code("payment_declined")
	if s := c.subscription(ana); s.Canceled() || !s.HasPrice("pro") {
		t.Errorf("after Resume the subscription is %+v", s)
	}
	// Somebody ends it in the Dashboard.
	now := time.Now().Unix()
	api.Edit(sub.ID, map[string]any{"status": "canceled", "ended_at": now})
	c.webhook(api.Event("customer.subscription.deleted", sub.ID)).OK()
	c.HTTP("GET /reports", as(ana)).Status(402)

	c.HTTP("POST /orders", as(ana), origotest.JSON(map[string]any{"order_id": "order-7", "quantity": 3})).OK().Decode(&out)
	c.webhook(api.Pay(checkoutID(out.URL))).OK()
	if len(*completed) != 2 || (*completed)[1].Reference != "order-7" || (*completed)[1].Quantity != 3 || (*completed)[1].Price != "credits" || (*completed)[1].Customer != "1" {
		t.Errorf("the app received the checkouts %+v", *completed)
	}
}

// A live key on the database of a test key, and the way out in the documentation of the driver.
func TestStripeOtherMode(t *testing.T) {
	c, _, _ := startStripe(t)
	c.HTTP("POST /subscribe", as(ana)).OK()
	exec := func(query string) {
		t.Helper()
		c.run(func(ctx context.Context) error { _, err := db.Exec(ctx, query); return err })
	}
	exec("UPDATE billing_customers SET provider_id = 'cus_test_mode'")
	c.HTTP("POST /subscribe", as(ana)).Status(500)
	exec("DELETE FROM billing_customers WHERE provider = 'stripe'")
	c.HTTP("POST /subscribe", as(ana)).OK()
}

// A key of another account or mode must not take away what the customers paid for.
func TestStripeWrongKeyKeepsTheSubscriptions(t *testing.T) {
	c, api, _ := startStripe(t)
	var out billinge2e.SubscribeOutput
	c.HTTP("POST /subscribe", as(ana)).OK().Decode(&out)
	c.webhook(api.Pay(checkoutID(out.URL))).OK()
	c.HTTP("GET /reports", as(ana)).OK()

	unknown := func() {
		const body = `{"error":{"type":"invalid_request_error","code":"resource_missing","param":%q}}`
		api.Answer(stripetest.Answer{Status: 400, Body: fmt.Sprintf(body, "customer")}, stripetest.Answer{Status: 404, Body: fmt.Sprintf(body, "id")})
	}
	header, event := api.Event("customer.subscription.updated", c.subscription(ana).ID)
	unknown()
	c.webhook(header, event).Status(500) // Stripe sends it again
	c.HTTP("GET /reports", as(ana)).OK()
	c.run(func(ctx context.Context) error {
		unknown()
		if err := billing.For(ana).Cancel(ctx); err == nil || errors.Is(err, billing.ErrNoSubscription) {
			t.Errorf("Cancel with the wrong key = %v, want the error of Stripe", err)
		}
		return nil
	})
	c.HTTP("GET /reports", as(ana)).OK()
	c.webhook(header, event).OK()
	c.HTTP("GET /reports", as(ana)).OK()
}

// The way out in the documentation of the driver for a customer created with the wrong key.
func TestStripeCustomerOfTheWrongKey(t *testing.T) {
	c, _, _ := startStripe(t)
	c.HTTP("POST /subscribe", as(ana)).OK()
	c.HTTP("POST /subscribe", as(bob)).OK()
	exec := func(query string) {
		t.Helper()
		c.run(func(ctx context.Context) error { _, err := db.Exec(ctx, query); return err })
	}
	exec("UPDATE billing_customers SET provider_id = 'cus_other', created_at = '2026-12-01 09:00:01+00:00' WHERE customer_id = '2'")
	c.HTTP("POST /subscribe", as(bob)).Status(500)
	exec("DELETE FROM billing_customers WHERE provider = 'stripe' AND created_at BETWEEN '2026-12-01 09:00+00' AND '2026-12-01 11:30+00'")
	if n := c.count("billing_customers"); n != 1 {
		t.Errorf("%d customers are left, want that of ana", n)
	}
	c.HTTP("POST /subscribe", as(bob)).OK()
}

func TestStripeDeletedCustomer(t *testing.T) {
	c, api, _ := startStripe(t)
	var out billinge2e.SubscribeOutput
	c.HTTP("POST /subscribe", as(ana)).OK().Decode(&out)
	c.webhook(api.Pay(checkoutID(out.URL))).OK()
	c.HTTP("GET /reports", as(ana)).OK()
	var customer string
	c.run(func(ctx context.Context) (err error) { customer, err = billing.For(ana).CustomerID(ctx); return err })
	api.DeleteCustomer(customer)
	c.webhook(api.Event("customer.deleted", customer)).OK()
	c.HTTP("GET /reports", as(ana)).Status(402)
}

func TestStripeUnavailable(t *testing.T) {
	c, api, _ := startStripe(t)
	busy := stripetest.Answer{Status: 429, Body: `{"error":{"type":"invalid_request_error","code":"rate_limit"}}`}
	api.Answer(busy, busy, busy)
	c.HTTP("POST /subscribe", as(ana)).Status(503).Code("billing_unavailable")
	api.Answer(stripetest.Answer{Status: 401, Body: `{"error":{"type":"invalid_request_error"}}`})
	c.HTTP("POST /subscribe", as(ana)).Status(500)
	c.HTTP("POST /subscribe", as(ana)).OK()
	api.Answer(stripetest.Answer{Status: 401})
	c.run(func(ctx context.Context) error {
		e, ok := errors.AsType[*stripe.APIError](billing.For(ana).Sync(ctx))
		if !ok || e.Status != 401 {
			t.Errorf("Sync = %v, want an APIError", e)
		}
		return nil
	})
}

package stripe

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/billing"
	"github.com/go-origo/origo/billing/billingtest"
	"github.com/go-origo/origo/billing/internal/stripetest"
	"github.com/go-origo/origo/core"
)

func start(t testing.TB, query string) (*provider, *stripetest.Server) {
	t.Helper()
	s := stripetest.New(t)
	p, err := newProvider("stripe://"+stripetest.Key+"@default"+query, stripetest.Secret)
	if err != nil {
		t.Fatal(err)
	}
	p.url, p.wait = s.URL, time.Millisecond
	return p, s
}

func newCustomer(t testing.TB, p *provider) string {
	t.Helper()
	id, err := p.CreateCustomer(t.Context(), billing.Customer{ID: "1", Email: "customer@example.com", Name: "Customer"})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func request(customer string) billing.CheckoutRequest {
	return billing.CheckoutRequest{
		CustomerID: customer, Price: "price_1Pro", Subscription: true, Quantity: 1,
		SuccessURL: "https://app.example.com/billing?checkout=success",
		CancelURL:  "https://app.example.com/billing?checkout=canceled",
	}
}

func subscribe(t testing.TB, p *provider, s *stripetest.Server, customer string) billing.Subscription {
	t.Helper()
	c, err := p.Checkout(t.Context(), request(customer))
	if err != nil {
		t.Fatal(err)
	}
	s.Pay(c.ID)
	return only(t, p, customer)
}

func only(t testing.TB, p *provider, customer string) billing.Subscription {
	t.Helper()
	subs, err := p.Subscriptions(t.Context(), customer)
	if err != nil || len(subs) != 1 {
		t.Fatalf("Subscriptions = %+v, %v, want one", subs, err)
	}
	return subs[0]
}

func TestContract(t *testing.T) {
	billingtest.Run(t, func(t *testing.T) billingtest.Subject {
		p, s := start(t, "")
		return billingtest.Subject{
			Provider: p, Price: "price_1Pro", Other: "price_1Team", Item: "price_1Credits",
			Pay: func(_ testing.TB, c billing.Checkout) (http.Header, []byte) { return s.Pay(c.ID) },
		}
	})
}

func TestUpdateCustomer(t *testing.T) {
	p, s := start(t, "")
	customer := newCustomer(t, p)
	s.Calls()
	if err := p.UpdateCustomer(t.Context(), customer, billing.Customer{ID: "1", Name: "New name"}); err != nil {
		t.Fatal(err)
	}
	// Stripe keeps a field that is not sent.
	want := url.Values{"email": {""}, "name": {"New name"}}
	if calls := s.Calls(); len(calls) != 1 || calls[0].Path != "/v1/customers/"+customer || calls[0].Form.Encode() != want.Encode() {
		t.Errorf("Stripe received %+v, want %v", calls, want)
	}
}

func TestCheckoutForm(t *testing.T) {
	base := url.Values{
		"mode": {"subscription"}, "customer": {"cus_1"}, "line_items[0][price]": {"price_1Pro"}, "line_items[0][quantity]": {"1"},
		"success_url": {"https://app.example.com/billing?checkout=success"}, "cancel_url": {"https://app.example.com/billing?checkout=canceled"},
		"metadata[origo_price]": {"price_1Pro"}, "metadata[origo_quantity]": {"1"},
	}
	for _, tc := range []struct {
		name, query string
		change      func(*billing.CheckoutRequest)
		want        url.Values // besides base
	}{
		{"subscription", "", func(*billing.CheckoutRequest) {}, nil},
		{"trial", "", func(r *billing.CheckoutRequest) { r.TrialDays = 14 }, url.Values{"subscription_data[trial_period_days]": {"14"}}},
		{"payment", "", func(r *billing.CheckoutRequest) { r.Subscription, r.Quantity, r.Reference = false, 3, "order-7" }, url.Values{
			"mode": {"payment"}, "line_items[0][quantity]": {"3"}, "metadata[origo_quantity]": {"3"}, "client_reference_id": {"order-7"},
		}},
		{"automatic tax", "?tax=automatic", func(*billing.CheckoutRequest) {}, url.Values{
			"automatic_tax[enabled]": {"true"}, "customer_update[address]": {"auto"},
		}},
		{"managed payments", "?tax=managed", func(*billing.CheckoutRequest) {}, url.Values{"managed_payments[enabled]": {"true"}}},
		{"extra", "", func(r *billing.CheckoutRequest) {
			r.Extra = []billing.Extra{
				Param("allow_promotion_codes", "true"), Param("subscription_data[metadata][plan]", "a b&c=d"),
				{Driver: "paddle", Key: "customer", Value: "x"},
			}
		}, url.Values{"allow_promotion_codes": {"true"}, "subscription_data[metadata][plan]": {"a b&c=d"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, s := start(t, tc.query)
			r := request(newCustomer(t, p))
			tc.change(&r)
			c, err := p.Checkout(t.Context(), r)
			if err != nil || !strings.HasPrefix(c.URL, "https://checkout.stripe.com/") {
				t.Fatalf("Checkout = %+v, %v", c, err)
			}
			want := url.Values{}
			for _, values := range []url.Values{base, tc.want} {
				for name, value := range values {
					want[name] = value
				}
			}
			calls := s.Calls()
			if got := calls[len(calls)-1].Form; got.Encode() != want.Encode() {
				t.Errorf("the form is\n%v, want\n%v", got, want)
			}
		})
	}
}

func TestParamCannotReplaceAField(t *testing.T) {
	p, s := start(t, "")
	r := request(newCustomer(t, p))
	s.Calls()
	for _, extra := range [][]billing.Extra{
		{Param("customer", "cus_2")}, {Param("metadata[origo_quantity]", "9")}, {Param("locale", "it"), Param("locale", "fr")},
	} {
		r.Extra = extra
		if _, err := p.Checkout(t.Context(), r); err == nil || !strings.Contains(err.Error(), extra[len(extra)-1].Key) {
			t.Errorf("Checkout with %+v = %v", extra, err)
		}
	}
	if calls := s.Calls(); len(calls) != 0 {
		t.Errorf("Stripe received %+v", calls)
	}
}

func TestSubscriptionStates(t *testing.T) {
	const created, trial, periodEnd, cancelAt, ended = 1000, 2000, 3000, 4000, 5000
	item := `"items":{"data":[{"id":"si_1","price":{"id":"price_1"},"quantity":1,"current_period_end":2500},{"id":"si_2","price":{"id":"price_2"},"current_period_end":3000}]}`
	for _, tc := range []struct {
		fields string
		status billing.Status
		trial  int64
		ends   int64
	}{
		{`"status":"active"`, billing.StatusActive, 0, 0},
		{`"status":"trialing","trial_end":2000`, billing.StatusTrialing, trial, 0},
		{`"status":"past_due"`, billing.StatusPastDue, 0, 0},
		{`"status":"unpaid"`, billing.StatusUnpaid, 0, 0},
		{`"status":"incomplete"`, billing.StatusIncomplete, 0, 0},
		{`"status":"paused","trial_end":2000`, billing.StatusPaused, trial, 0},
		{`"status":"incomplete_expired","ended_at":5000`, billing.StatusCanceled, 0, ended},
		{`"status":"canceled","cancel_at":4000,"canceled_at":4500,"ended_at":5000`, billing.StatusCanceled, 0, ended},
		{`"status":"active","cancel_at":4000,"cancel_at_period_end":false`, billing.StatusActive, 0, cancelAt},
		{`"status":"active","cancel_at":4000,"cancel_at_period_end":true`, billing.StatusActive, 0, cancelAt},
		{`"status":"active","cancel_at":null,"cancel_at_period_end":true`, billing.StatusActive, 0, periodEnd},
		{`"status":"frozen"`, "frozen", 0, 0},
	} {
		var s subscription
		if err := json.Unmarshal([]byte(`{"id":"sub_1","created":1000,`+tc.fields+`,`+item+`}`), &s); err != nil {
			t.Fatal(err)
		}
		got := s.billing()
		unix := func(at *time.Time) int64 {
			if at == nil {
				return 0
			}
			return at.Unix()
		}
		if got.ID != "sub_1" || got.Status != tc.status || got.CreatedAt.Unix() != created || unix(got.TrialEndsAt) != tc.trial ||
			unix(got.EndsAt) != tc.ends || !slices.Equal(got.Prices, []string{"price_1", "price_2"}) {
			t.Errorf("%s is %+v", tc.fields, got)
		}
	}
}

// The portal cancels with cancel_at alone in the flexible billing mode, the default of Stripe.
func TestUndoACancellationOfThePortal(t *testing.T) {
	for name, undo := range map[string]func(*provider, billing.Subscription) error{
		"resume": func(p *provider, s billing.Subscription) error { return p.Resume(t.Context(), s) },
		"swap":   func(p *provider, s billing.Subscription) error { return p.Swap(t.Context(), s, "price_1Team") },
	} {
		t.Run(name, func(t *testing.T) {
			p, s := start(t, "")
			customer := newCustomer(t, p)
			sub := subscribe(t, p, s, customer)
			end := time.Now().Add(48 * time.Hour).Unix()
			s.Edit(sub.ID, map[string]any{"cancel_at": end})
			if sub = only(t, p, customer); !sub.OnGracePeriod() || sub.EndsAt.Unix() != end {
				t.Fatalf("the subscription is %+v, want one that ends at %d", sub, end)
			}
			if err := undo(p, sub); err != nil {
				t.Fatal(err)
			}
			if sub = only(t, p, customer); sub.Canceled() {
				t.Errorf("the subscription is still canceled: %+v", sub)
			}
			s.Calls()
			if err := p.Resume(t.Context(), sub); err != nil {
				t.Error(err)
			}
			if calls := s.Calls(); len(calls) != 1 {
				t.Errorf("Resume of a subscription that is not canceled sent %+v", calls)
			}
		})
	}
}

func TestSwapReplacesEveryPrice(t *testing.T) {
	p, s := start(t, "")
	customer := newCustomer(t, p)
	sub := subscribe(t, p, s, customer)
	s.AddItem(sub.ID, "price_1Seats", 4)
	s.Calls()
	if err := p.Swap(t.Context(), sub, "price_1Team"); err != nil {
		t.Fatal(err)
	}
	calls := s.Calls()
	form := calls[len(calls)-1].Form
	if form.Get("items[0][quantity]") != "1" || form.Get("items[1][deleted]") != "true" || form.Get("payment_behavior") != "error_if_incomplete" {
		t.Errorf("Swap sent %v", form)
	}
	if sub = only(t, p, customer); !slices.Equal(sub.Prices, []string{"price_1Team"}) {
		t.Errorf("after Swap the prices are %v", sub.Prices)
	}
}

func TestSwapDeclined(t *testing.T) {
	p, s := start(t, "")
	customer := newCustomer(t, p)
	sub := subscribe(t, p, s, customer)
	s.DeclineCards()
	if err := p.Swap(t.Context(), sub, "price_1Year"); !errors.Is(err, billing.ErrPaymentDeclined) {
		t.Fatalf("Swap = %v, want ErrPaymentDeclined", err)
	}
	if sub = only(t, p, customer); !slices.Equal(sub.Prices, []string{"price_1Pro"}) {
		t.Errorf("the prices are %v", sub.Prices)
	}
}

func TestCancelNowWithALostAnswer(t *testing.T) {
	lost := stripetest.Answer{Status: 500, Applied: true}
	p, s := start(t, "")
	customer := newCustomer(t, p)
	sub := subscribe(t, p, s, customer)
	s.Answer(lost)
	if err := p.Cancel(t.Context(), sub, true); err != nil {
		t.Fatalf("Cancel = %v, though Stripe canceled the subscription", err)
	}
	if sub = only(t, p, customer); !sub.Ended() {
		t.Errorf("the subscription is %+v", sub)
	}

	p, s = start(t, "")
	sub = subscribe(t, p, s, newCustomer(t, p))
	s.Answer(stripetest.Answer{Status: 403})
	if e, ok := errors.AsType[*APIError](p.Cancel(t.Context(), sub, true)); !ok || e.Status != 403 {
		t.Errorf("Cancel of a subscription that goes on = %v, want the refusal", e)
	}
	s.Calls()
	s.Answer(stripetest.Answer{Status: 500}, stripetest.Answer{Status: 500}, stripetest.Answer{Status: 500})
	if err := p.Cancel(t.Context(), sub, true); !errors.Is(err, billing.ErrUnavailable) || len(s.Calls()) != 3 {
		t.Errorf("Cancel without Stripe = %v, want ErrUnavailable after 3 calls", err)
	}
}

func TestUnknownCustomer(t *testing.T) {
	p, _ := start(t, "")
	for name, err := range map[string]error{
		"Checkout":      second(p.Checkout(t.Context(), request("cus_other"))),
		"Portal":        second(p.Portal(t.Context(), "cus_other", "https://app.example.com")),
		"Subscriptions": second(p.Subscriptions(t.Context(), "cus_other")),
		"Invoices":      second(p.Invoices(t.Context(), "cus_other")),
		"Update":        p.UpdateCustomer(t.Context(), "cus_other", billing.Customer{ID: "1"}),
	} {
		if err == nil || !strings.Contains(err.Error(), "does not know the customer") || strings.Contains(err.Error(), "cus_other") || strings.Contains(err.Error(), "settings") {
			t.Errorf("%s = %v", name, err)
		}
	}
}

// Only a customer deleted at Stripe has no subscriptions any more.
func TestDeletedCustomer(t *testing.T) {
	p, s := start(t, "")
	customer := newCustomer(t, p)
	subscribe(t, p, s, customer)
	s.DeleteCustomer(customer)
	if subs, err := p.Subscriptions(t.Context(), customer); err != nil || len(subs) != 0 {
		t.Errorf("Subscriptions = %+v, %v, want none", subs, err)
	}
	if list, err := p.Invoices(t.Context(), customer); err != nil || len(list) != 0 {
		t.Errorf("Invoices = %+v, %v, want none", list, err)
	}
	s.Answer(stripetest.Answer{Status: 400, Body: noSuchCustomer}, stripetest.Answer{Status: 401})
	if subs, err := p.Subscriptions(t.Context(), customer); err == nil {
		t.Errorf("Subscriptions = %+v without an answer about the customer", subs)
	}
}

const noSuchCustomer = `{"error":{"type":"invalid_request_error","code":"resource_missing","param":"customer"}}`

// A subscription can disappear between two pages.
func TestObjectMissingBetweenPages(t *testing.T) {
	p, s := start(t, "")
	customer := newCustomer(t, p)
	s.Answer(stripetest.Answer{Status: 200, Body: `{"object":"list","has_more":true,"data":[{"id":"sub_gone","status":"active"}]}`})
	subs, err := p.Subscriptions(t.Context(), customer)
	if e, ok := errors.AsType[*APIError](err); !ok || e.Param != "starting_after" {
		t.Errorf("Subscriptions = %+v, %v, want the error of the second page", subs, err)
	}
}

func TestPortalWithoutSettings(t *testing.T) {
	p, s := start(t, "")
	customer := newCustomer(t, p)
	s.Answer(stripetest.Answer{Status: 400, Body: `{"error":{"type":"invalid_request_error","message":"No configuration provided for customer@example.com"}}`})
	_, err := p.Portal(t.Context(), customer, "https://app.example.com")
	if e, ok := errors.AsType[*APIError](err); !ok || e.Status != 400 || !strings.Contains(err.Error(), "settings of the customer portal") || strings.Contains(err.Error(), "example.com") {
		t.Errorf("Portal = %v", err)
	}
}

func TestInvoices(t *testing.T) {
	p, s := start(t, "")
	customer := newCustomer(t, p)
	paid := s.AddInvoice(customer, "paid")
	draft := s.AddInvoice(customer, "draft")
	open := s.AddInvoice(customer, "open")
	s.AddInvoice(customer, "void")
	list, err := p.Invoices(t.Context(), customer)
	if err != nil || len(list) != 2 || list[0].ID != open || list[0].Paid || list[1].ID != paid || !list[1].Paid {
		t.Fatalf("Invoices = %+v, %v", list, err)
	}
	if i := list[1]; i.Number == "" || i.Total != 900 || i.Currency != "EUR" || time.Since(i.CreatedAt) > time.Minute {
		t.Errorf("the invoice is %+v", i)
	}
	s.Calls()
	for _, id := range []string{draft, "in_unknown", customer} {
		if u, err := p.InvoiceURL(t.Context(), customer, id); u != "" || !errors.Is(err, billing.ErrInvoiceNotFound) {
			t.Errorf("InvoiceURL(%q) = %q, %v", id, u, err)
		}
	}
	s.Calls()
	for _, id := range []string{"", "..", "../customers/" + customer, "in_1?expand[]=customer", strings.Repeat("a", 300)} {
		if _, err := p.InvoiceURL(t.Context(), customer, id); !errors.Is(err, billing.ErrInvoiceNotFound) {
			t.Errorf("InvoiceURL(%q) = %v", id, err)
		}
	}
	if calls := s.Calls(); len(calls) != 0 {
		t.Errorf("Stripe received %+v", calls)
	}
}

func TestPagination(t *testing.T) {
	p, s := start(t, "")
	customer := newCustomer(t, p)
	var oldest string
	for i := range 230 {
		if id := s.AddInvoice(customer, "paid"); i == 0 {
			oldest = id
		}
	}
	s.Calls()
	list, err := p.Invoices(t.Context(), customer)
	if err != nil || len(list) != 230 || list[229].ID != oldest {
		t.Fatalf("Invoices returned %d, %v", len(list), err)
	}
	if calls := s.Calls(); len(calls) != 3 {
		t.Errorf("Invoices took %d calls, want 3", len(calls))
	}
	for range 300 {
		s.AddInvoice(customer, "paid")
	}
	if list, err = p.Invoices(t.Context(), customer); err != nil || len(list) != 500 {
		t.Errorf("Invoices returned %d, %v, want the newest 500", len(list), err)
	}
}

func TestRetries(t *testing.T) {
	answer := func(status int, header ...string) stripetest.Answer {
		a := stripetest.Answer{Status: status, Header: http.Header{}, Body: `{"error":{"type":"api_error","code":"lock_timeout"}}`}
		if len(header) == 2 {
			a.Header.Set(header[0], header[1])
		}
		return a
	}
	for _, tc := range []struct {
		name    string
		answers []stripetest.Answer
		calls   int
		want    error // nil for a success
	}{
		{"lock", []stripetest.Answer{answer(409)}, 2, nil},
		{"too many", []stripetest.Answer{answer(429), answer(429)}, 3, nil},
		{"broken", []stripetest.Answer{answer(500), answer(503), answer(502)}, 3, billing.ErrUnavailable},
		{"told not to", []stripetest.Answer{answer(503, "Stripe-Should-Retry", "false")}, 1, billing.ErrUnavailable},
		{"declined", []stripetest.Answer{answer(402)}, 1, billing.ErrPaymentDeclined},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, s := start(t, "")
			s.Answer(tc.answers...)
			id, err := p.CreateCustomer(t.Context(), billing.Customer{ID: "1"})
			if !errors.Is(err, tc.want) || (err == nil) != (id != "") {
				t.Errorf("CreateCustomer = %q, %v, want %v", id, err, tc.want)
			}
			calls := s.Calls()
			if len(calls) != tc.calls {
				t.Fatalf("Stripe received %d calls, want %d", len(calls), tc.calls)
			}
			for _, c := range calls {
				if c.Key == "" || c.Key != calls[0].Key {
					t.Errorf("the idempotency keys are %+v", calls)
				}
			}
		})
	}
}

func TestIdempotencyKeys(t *testing.T) {
	p, s := start(t, "")
	customer := newCustomer(t, p)
	sub := subscribe(t, p, s, customer)
	if err := p.Cancel(t.Context(), sub, false); err != nil {
		t.Fatal(err)
	}
	if err := p.Cancel(t.Context(), sub, true); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Portal(t.Context(), customer, "https://app.example.com"); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, c := range s.Calls() {
		if post := c.Method == http.MethodPost; post != (c.Key != "") || post && seen[c.Key] {
			t.Errorf("%s %s has the key %q", c.Method, c.Path, c.Key)
		}
		seen[c.Key] = true
	}
}

// No error may hold the key, an email or a card.
func TestErrors(t *testing.T) {
	const leak = `{"error":{"type":"invalid_request_error","code":"parameter_unknown","param":"no_such","message":"customer@example.com 4242"}}`
	for _, tc := range []struct {
		name   string
		answer stripetest.Answer
		public error // nil for an internal error
		want   string
	}{
		{"key", stripetest.Answer{Status: 401, Body: leak}, nil, "Stripe does not accept the key of BILLING_URL"},
		{"permission", stripetest.Answer{Status: 403, Body: leak}, nil, "lacks a permission"},
		{"call", stripetest.Answer{Status: 400, Body: leak}, nil, "stripe: 400 type=invalid_request_error code=parameter_unknown param=no_such request=req_123"},
		{"quoted", stripetest.Answer{Status: 400, Body: `{"error":{"type":"x","param":"customer@example.com 4242","code":"4242 4242"}}`}, nil, "stripe: 400 type=x request=req_123"},
		{"not JSON", stripetest.Answer{Status: 400, Body: "customer@example.com"}, nil, "stripe: 400 request=req_123"},
		{"redirect", stripetest.Answer{Status: 302, Header: http.Header{"Location": {"/v1/elsewhere"}}}, nil, "stripe: 302 request=req_123"},
		{"success, not JSON", stripetest.Answer{Status: 200, Body: `{"id":4242,"email":"customer@example.com"}`}, nil, "not the expected JSON"},
		{"dependency", stripetest.Answer{Status: 424, Body: leak}, billing.ErrUnavailable, "stripe: 424"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, s := start(t, "")
			s.Answer(tc.answer, tc.answer, tc.answer)
			_, err := p.CreateCustomer(t.Context(), billing.Customer{ID: "1", Email: "customer@example.com"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CreateCustomer = %v, want %q", err, tc.want)
			}
			for _, secret := range []string{stripetest.Key, "example.com", "4242"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("the error quotes %q: %v", secret, err)
				}
			}
			if got := errors.Is(err, billing.ErrUnavailable) || errors.Is(err, billing.ErrPaymentDeclined); got != (tc.public != nil) || tc.public != nil && !errors.Is(err, tc.public) {
				t.Errorf("CreateCustomer = %v, want %v for clients", err, tc.public)
			}
		})
	}
}

func TestNoAnswer(t *testing.T) {
	p, s := start(t, "")
	s.Close()
	_, err := p.Subscriptions(t.Context(), "cus_123")
	if !errors.Is(err, billing.ErrUnavailable) || strings.Contains(err.Error(), "cus_123") {
		t.Errorf("Subscriptions = %v, want ErrUnavailable without the customer", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := p.Subscriptions(ctx, "cus_123"); !errors.Is(err, context.Canceled) || errors.Is(err, billing.ErrUnavailable) {
		t.Errorf("Subscriptions of a caller that left = %v", err)
	}
}

// A 404 that is not Stripe's must not look like a customer without subscriptions.
func TestOnlyStripeSaysThatACustomerIsMissing(t *testing.T) {
	p, s := start(t, "")
	s.Answer(stripetest.Answer{Status: 404, Body: "not found"})
	if subs, err := p.Subscriptions(t.Context(), "cus_1"); err == nil {
		t.Errorf("Subscriptions = %+v without an error", subs)
	}
}

func TestSignature(t *testing.T) {
	body := []byte(`{"id":"evt_1","object":"event","type":"invoice.paid","data":{"object":{"object":"invoice","customer":"cus_1"}}}`)
	at := time.Unix(1492774577, 0)
	// Computed with openssl dgst -sha256 -hmac, over "1492774577." and body.
	const known = "2653db620449777beae9238926e20597213ad914187bd68322ffbfb144fe0409"
	sign := func(secrets ...string) string { return stripetest.Sign(body, at, secrets...) }
	for _, tc := range []struct {
		name, secrets, header string
		now                   time.Time
		want                  string // empty for a valid one
	}{
		{"known", "whsec_123", "t=1492774577,v1=" + known, at, ""},
		{"spaces", "whsec_123", "t=1492774577, v1=" + known, at, ""},
		{"5 minutes later", "whsec_123", sign("whsec_123"), at.Add(5 * time.Minute), ""},
		{"later", "whsec_123", sign("whsec_123"), at.Add(5*time.Minute + time.Second), "last 5 minutes"},
		{"from the future", "whsec_123", sign("whsec_123"), at.Add(-5*time.Minute - time.Second), "last 5 minutes"},
		{"wrong secret", "whsec_other", sign("whsec_123"), at, "BILLING_WEBHOOK_SECRET"},
		{"two signatures", "whsec_123", sign("whsec_old", "whsec_123"), at, ""},
		{"two secrets, the old one", "whsec_new, whsec_123", sign("whsec_123"), at, ""},
		{"two secrets, the new one", "whsec_new,whsec_123", sign("whsec_new"), at, ""},
		{"two secrets, neither", "whsec_new,whsec_123", sign("whsec_other"), at, "BILLING_WEBHOOK_SECRET"},
		{"another time", "whsec_123", "t=1492774578,v1=" + known, at, "BILLING_WEBHOOK_SECRET"},
		{"only v0", "whsec_123", "t=1492774577,v0=" + known, at, "no Stripe-Signature"},
		{"not hex", "whsec_123", "t=1492774577,v1=zz", at, "no Stripe-Signature"},
		{"no time", "whsec_123", "v1=" + known, at, "no Stripe-Signature"},
		{"none", "whsec_123", "", at, "no Stripe-Signature"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := newProvider("stripe://sk_test_1", tc.secrets)
			if err != nil {
				t.Fatal(err)
			}
			e, err := p.Webhook(http.Header{"Stripe-Signature": {tc.header}}, body, tc.now)
			switch {
			case tc.want == "" && (err != nil || e.ID != "evt_1" || e.CustomerID != "cus_1"):
				t.Errorf("Webhook = %+v, %v", e, err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("Webhook = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestEvents(t *testing.T) {
	const paid = `"object":"checkout.session","id":"cs_1","customer":"cus_1","mode":"payment","amount_total":2700,"currency":"eur","client_reference_id":"order-7","metadata":{"origo_price":"price_1","origo_quantity":"3"}`
	completed := &billing.CompletedCheckout{ID: "cs_1", Price: "price_1", Quantity: 3, Reference: "order-7", Total: 2700, Currency: "EUR"}
	p, _ := start(t, "")
	for _, tc := range []struct {
		kind, data, customer string
		checkout             *billing.CompletedCheckout
		bad                  bool
	}{
		{"checkout.session.completed", `{"object":{` + paid + `,"payment_status":"paid"}}`, "cus_1", completed, false},
		{"checkout.session.completed", `{"object":{` + paid + `,"payment_status":"unpaid"}}`, "cus_1", nil, false},
		{"checkout.session.async_payment_succeeded", `{"object":{` + paid + `,"payment_status":"paid"}}`, "cus_1", completed, false},
		{"checkout.session.async_payment_failed", `{"object":{` + paid + `,"payment_status":"unpaid"}}`, "cus_1", nil, false},
		// Of a payment link, or made by the app itself.
		{"checkout.session.completed", `{"object":{"object":"checkout.session","id":"cs_2","customer":null,"client_reference_id":null,"payment_status":"paid","metadata":{}}}`, "", nil, false},
		{"checkout.session.completed", `{"object":{"object":"checkout.session","id":"cs_3","payment_status":"paid","metadata":{"origo_price":"price_1"}}}`, "", nil, true},
		{"checkout.session.completed", `{}`, "", nil, true},
		{"customer.subscription.updated", `{"object":{"object":"subscription","id":"sub_1","customer":"cus_1"},"previous_attributes":{"status":"trialing"}}`, "cus_1", nil, false},
		{"invoice.payment_failed", `{"object":{"object":"invoice","id":"in_1","customer":"cus_1"}}`, "cus_1", nil, false},
		{"customer.deleted", `{"object":{"object":"customer","id":"cus_1"}}`, "cus_1", nil, false},
		{"charge.dispute.created", `{"object":{"object":"dispute","id":"du_1"}}`, "", nil, false},
		{"v2.core.event_destination.ping", `null`, "", nil, false},
		{"something.new", `{"object":{"customer":{"id":"cus_1"}}}`, "", nil, false},
	} {
		body := []byte(`{"id":"evt_1","object":"event","api_version":"2019-12-03","type":"` + tc.kind + `","data":` + tc.data + `}`)
		header := http.Header{"Stripe-Signature": {stripetest.Sign(body, time.Now(), stripetest.Secret)}}
		e, err := p.Webhook(header, body, time.Now())
		if tc.bad {
			if err == nil {
				t.Errorf("%s with %s was accepted", tc.kind, tc.data)
			}
			continue
		}
		if err != nil || e.ID != "evt_1" || e.Type != tc.kind || e.CustomerID != tc.customer || string(e.Payload) != string(body) {
			t.Errorf("%s = %+v, %v", tc.kind, e, err)
		}
		if (e.Checkout == nil) != (tc.checkout == nil) || e.Checkout != nil && *e.Checkout != *tc.checkout {
			t.Errorf("%s has the checkout %+v, want %+v", tc.kind, e.Checkout, tc.checkout)
		}
	}
	body := []byte("not JSON")
	if _, err := p.Webhook(http.Header{"Stripe-Signature": {stripetest.Sign(body, time.Now(), stripetest.Secret)}}, body, time.Now()); err == nil {
		t.Error("Webhook accepted what is not JSON")
	}
}

func TestURL(t *testing.T) {
	for raw, want := range map[string][2]string{
		"stripe://sk_live_AbC":                       {"sk_live_AbC", ""},
		"stripe://rk_test_AbC":                       {"rk_test_AbC", ""},
		"stripe://sk_live_AbC@default":               {"sk_live_AbC", ""},
		"stripe://sk_live_AbC@default?tax=automatic": {"sk_live_AbC", "automatic"},
		"stripe://sk_live_AbC?tax=managed":           {"sk_live_AbC", "managed"},
	} {
		if key, tax, err := parseURL(raw); err != nil || key != want[0] || tax != want[1] {
			t.Errorf("parseURL(%q) = %q, %q, %v", raw, key, tax, err)
		}
	}
	for _, raw := range []string{
		"", "s3cret", "sk_live_s3cret", "https://sk_live_s3cret", "stripe://", "stripe://default", "stripe://pk_live_s3cret",
		"stripe://sk_org_live_s3cret", "stripe://sk_live_s3cret@example.com", "stripe://sk_live_s3cret:x@default", "stripe://sk_live_s3cret/x",
		"stripe://sk_live_s3cret#x", "stripe://sk_live_%zz", "stripe://sk_live_s3cret?tax=s3cret", "stripe://sk_live_s3cret?tax=",
		"stripe://sk_live_s3cret?s3cret=automatic", "stripe://sk_live_s3cret?tax=managed&tax=managed", "stripe://sk_live_s3cret?tax=%zz",
	} {
		if err := validate(raw, ""); err == nil || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "BILLING_URL") {
			t.Errorf("validate(%q) = %v", raw, err)
		}
	}
	for _, secret := range []string{"s3cret", "whsec_", "whsec_1,", "whsec_1,s3cret"} {
		if err := validate("stripe://sk_live_1", secret); err == nil || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "BILLING_WEBHOOK_SECRET") {
			t.Errorf("validate with the secret %q = %v", secret, err)
		}
		if _, err := open("stripe://sk_live_1", secret); err == nil {
			t.Errorf("open accepted the secret %q", secret)
		}
	}
	if err := validate("stripe://sk_live_1", "whsec_1,whsec_2"); err != nil {
		t.Error(err)
	}
	if p, err := open("stripe://sk_live_1", ""); p != nil || err == nil {
		t.Errorf("open without a secret = %v, %v", p, err)
	}
}

func TestDeploy(t *testing.T) {
	for _, tc := range []struct{ url, env, want string }{
		{"stripe://sk_live_1", "production", ""},
		{"stripe://sk_test_1", "production", "test key"},
		{"stripe://rk_test_1@default", "", "test key"},
		{"stripe://sk_live_1", "", ""},
		{"stripe://sk_test_live_1", "staging", ""},
		{"stripe://sk_live_test_1", "staging", "live key"},
		{"stripe://rk_live_1", "local", "live key"},
		{"nonsense", "production", ""},
	} {
		got := strings.Join(deploy(tc.url, tc.env), "\n")
		if (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
			t.Errorf("deploy(%q, %q) = %q, want %q", tc.url, tc.env, got, tc.want)
		}
	}
}

// The checks of the driver as env:check and deploy:check print them.
func TestBuiltinChecks(t *testing.T) {
	for _, tc := range []struct{ command, env, url, secret, want string }{
		{"deploy:check", "production", "stripe://sk_test_1", "whsec_1", "billing: BILLING_URL has a test key"},
		{"deploy:check", "staging", "stripe://sk_live_1", "whsec_1", "billing: BILLING_URL has a live key"},
		{"deploy:check", "production", "stripe://sk_live_1", "", "BILLING_WEBHOOK_SECRET is required"},
		{"env:check", "production", "stripe://pk_live_1", "whsec_1", "BILLING_URL must be stripe://KEY"},
		{"env:check", "production", "stripe://sk_live_1", "secret", "BILLING_WEBHOOK_SECRET must be the signing secret"},
	} {
		o := origo.Options[core.App]{
			Env: origo.NewEnv(map[string]string{
				"APP_ENV": tc.env, "BILLING_DRIVER": "stripe", "BILLING_URL": tc.url, "BILLING_WEBHOOK_SECRET": tc.secret,
				"BILLING_RETURN_URL": "https://app.example.com/billing",
			}),
			Configure: func(cfg *origo.Config, _ *origo.Env) {
				origo.Section[billing.Config](cfg).Drivers = []billing.Driver{Driver}
			},
		}
		var out, errOut bytes.Buffer
		origo.Builtin(o, []string{tc.command}, &out, &errOut)
		if got := out.String() + errOut.String(); !strings.Contains(got, tc.want) || strings.Contains(got, "live_1") || strings.Contains(got, "test_1") {
			t.Errorf("%s of %+v printed %s", tc.command, tc, got)
		}
	}
}

func FuzzWebhook(f *testing.F) {
	p, _ := start(f, "")
	f.Add("t=1,v1=00", []byte(`{"id":"evt_1","type":"checkout.session.completed","data":{"object":{"id":"cs_1","payment_status":"paid","metadata":{"origo_price":"p","origo_quantity":"1"}}}}`))
	f.Add("", []byte(`{"id":"evt_1","type":"x","data":{"object":{"customer":"cus_1"}}}`))
	f.Fuzz(func(t *testing.T, signature string, body []byte) {
		now := time.Unix(1, 0)
		if e, err := p.Webhook(http.Header{"Stripe-Signature": {signature}}, body, now); err == nil {
			t.Fatalf("Webhook accepted the forged %+v", e)
		}
		e, err := p.Webhook(http.Header{"Stripe-Signature": {stripetest.Sign(body, now, stripetest.Secret)}}, body, now)
		if err == nil && e.Checkout != nil && (e.Checkout.ID == "" || e.Checkout.Price == "") {
			t.Fatalf("Webhook completed %+v", e.Checkout)
		}
	})
}

func FuzzURL(f *testing.F) {
	f.Add("stripe://sk_live_1@default?tax=automatic")
	f.Add("stripe://rk_test_1")
	f.Fuzz(func(t *testing.T, raw string) {
		key, _, err := parseURL(raw)
		if err == nil && !keyPattern.MatchString(key) {
			t.Fatalf("parseURL(%q) = %q", raw, key)
		}
	})
}

// stripe-mock knows every parameter of the API: it refuses a wrong name or type, and answers
// with fixed objects. Start it with
//
//	docker run --rm -p 12111:12111 stripe/stripe-mock:v0.208.0
//	ORIGO_TEST_STRIPE_MOCK_URL=http://127.0.0.1:12111 go test ./stripe
func TestStripeMockTakesEveryCall(t *testing.T) {
	address := os.Getenv("ORIGO_TEST_STRIPE_MOCK_URL")
	if address == "" {
		t.Skip("ORIGO_TEST_STRIPE_MOCK_URL is not set")
	}
	for _, query := range []string{"", "?tax=automatic", "?tax=managed"} {
		p, err := newProvider("stripe://sk_test_123@default"+query, "whsec_123")
		if err != nil {
			t.Fatal(err)
		}
		p.url = address
		customer := newCustomer(t, p)
		if err := p.UpdateCustomer(t.Context(), customer, billing.Customer{ID: "1"}); err != nil {
			t.Errorf("UpdateCustomer: %v", err)
		}
		r := request(customer)
		r.TrialDays, r.Extra = 14, []billing.Extra{Param("allow_promotion_codes", "true")}
		if _, err := p.Checkout(t.Context(), r); err != nil {
			t.Errorf("Checkout%s: %v", query, err)
		}
		r = request(customer)
		r.Subscription, r.Quantity, r.Reference = false, 3, "order-7"
		if c, err := p.Checkout(t.Context(), r); err != nil || c.ID == "" {
			t.Errorf("Checkout%s of a payment = %+v, %v", query, c, err)
		}
		r.Extra = []billing.Extra{Param("allow_promotion_kodes", "true")}
		if e, ok := errors.AsType[*APIError](second(p.Checkout(t.Context(), r))); !ok || e.Status != 400 {
			t.Errorf("Checkout with an unknown field = %v, want a 400", e)
		}
	}
	p, err := newProvider("stripe://sk_test_123", "whsec_123")
	if err != nil {
		t.Fatal(err)
	}
	p.url = address
	if u, err := p.Portal(t.Context(), "cus_1", "https://app.example.com"); err != nil || u.URL == "" {
		t.Errorf("Portal = %+v, %v", u, err)
	}
	subs, err := p.Subscriptions(t.Context(), "cus_1")
	if err != nil || len(subs) == 0 || subs[0].ID == "" || len(subs[0].Prices) == 0 || subs[0].CreatedAt.Unix() == 0 {
		t.Fatalf("Subscriptions = %+v, %v", subs, err)
	}
	refused := errors.New("the customer is unknown")
	if err := p.gone(t.Context(), "cus_1", refused); !errors.Is(err, refused) {
		t.Errorf("gone = %v for a customer who was not deleted", err)
	}
	canceled := subscription{CancelAtPeriodEnd: true}
	portal := subscription{CancelAt: new(int64(1))}
	for name, err := range map[string]error{
		"Cancel":                 p.Cancel(t.Context(), subs[0], false),
		"Cancel now":             p.Cancel(t.Context(), subs[0], true),
		"Resume":                 p.Resume(t.Context(), subs[0]),
		"undo":                   p.post(t.Context(), subscriptionPath("sub_1"), canceled.resume(), nil),
		"undo one of the portal": p.post(t.Context(), subscriptionPath("sub_1"), portal.resume(), nil),
		"Swap":                   p.Swap(t.Context(), subs[0], "price_2"),
		"delete an item": p.post(t.Context(), subscriptionPath("sub_1"), url.Values{
			"items[0][id]": {"si_1"}, "items[0][price]": {"price_2"}, "items[1][id]": {"si_2"}, "items[1][deleted]": {"true"},
		}, nil),
		"Invoices": second(p.Invoices(t.Context(), "cus_1")),
	} {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := p.InvoiceURL(t.Context(), "cus_1", "in_1"); err != nil && !errors.Is(err, billing.ErrInvoiceNotFound) {
		t.Errorf("InvoiceURL: %v", err)
	}
}

func second[T any](_ T, err error) error { return err }

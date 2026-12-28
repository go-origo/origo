// Package stripe is the Stripe (https://stripe.com) driver of origo/billing: Checkout, the
// customer portal, subscriptions, hosted invoices and signed webhooks, on net/http without a
// third-party dependency.
//
// Its calls are checked with Stripe's emulator, not yet with a real account: try your flows in
// test mode before you go live.
//
// List the driver in the bootstrap, and the environment selects it. No other code changes:
//
//	origo.Section[billing.Config](cfg).Drivers = []billing.Driver{stripe.Driver}
//
//	BILLING_DRIVER=stripe
//	BILLING_URL=stripe://sk_live_...
//	BILLING_WEBHOOK_SECRET=whsec_...
//	BILLING_RETURN_URL=https://app.example.com/billing
//	BILLING_PRICES=pro=price_1Pro,team=price_1Team
//
// The URL is a secret key (sk_), or better a restricted one (rk_) that may write customers,
// checkout sessions, customer portal sessions and subscriptions, and read invoices. The longer
// stripe://sk_live_...@default is the same.
//
// # At Stripe
//
// Create a product with a price for each name of BILLING_PRICES, in the Dashboard or with a call,
// and put the IDs that start with price_ in BILLING_PRICES:
//
//	curl https://api.stripe.com/v1/prices -u sk_test_...: -d "product_data[name]=Pro" \
//		-d unit_amount=900 -d currency=eur -d "recurring[interval]=month"
//
// Save the settings of the customer portal once in the Dashboard: Stripe opens no portal before.
//
// Add a webhook endpoint with the address of the app's route, such as
// https://api.example.com/billing/webhook, for the events
//
//	checkout.session.completed
//	checkout.session.async_payment_succeeded
//	customer.subscription.created
//	customer.subscription.updated
//	customer.subscription.deleted
//	customer.subscription.paused
//	customer.subscription.resumed
//	invoice.paid
//	invoice.payment_failed
//
// and put its signing secret in BILLING_WEBHOOK_SECRET. While you roll the secret, set the old
// and the new one, separated by a comma. An endpoint may have any API version, and more events:
// they reach the listeners of billing.WebhookReceived.
//
// All of this exists apart for test mode, with keys that start with sk_test_ or rk_test_. The
// Stripe CLI sends its events to an app on your machine, and prints the secret to use there:
//
//	stripe listen --all-snapshot --forward-to localhost:8080/billing/webhook
//
// The customers are apart too, and the app stores their IDs: use a database for each mode. With a
// key of another mode or account, every call for a customer in billing_customers fails. The app
// keeps the subscriptions it has, and answers 500 to the webhooks about them, which Stripe sends
// again for up to three days in live mode. If the key is the mistake, set the right one and keep
// the rows. Only the customers created with the wrong key stay unknown, and their checkouts fail:
// delete the rows of the time when it was set.
//
// A customer deleted in the Dashboard has no subscriptions any more, and the checkouts and the
// portal fail. For such a customer, or if the new mode or account is the right one, delete the
// rows, which also deletes the app's copy of the subscriptions. The next checkout creates the
// customers again:
//
//	DELETE FROM billing_customers WHERE provider = 'stripe'                       -- a new mode or account
//	DELETE FROM billing_customers WHERE provider = 'stripe' AND customer_id = '7' -- one deleted customer
//
//	-- created with the wrong key, the times in UTC
//	DELETE FROM billing_customers WHERE provider = 'stripe' AND created_at BETWEEN '2026-12-28 09:00+00' AND '2026-12-28 11:30+00'
//
// # Tax
//
// Stripe computes no tax by default. stripe://sk_live_...@default?tax=automatic turns on Stripe
// Tax in every checkout, and ?tax=managed Managed Payments, where Stripe is the merchant of
// record. Both have to be set up in the Dashboard first.
//
// # What to know
//
// Param passes a checkout what only Stripe has. Swap replaces every price of the subscription, and
// the next invoice settles the difference, as with swap in Laravel Cashier. When Stripe asks for a
// payment at once, and the card is declined or needs a confirmation, it returns
// billing.ErrPaymentDeclined and changes nothing: the customer can change the card in the portal.
//
// Subscriptions and Invoices return the newest 500. Invoices leaves out drafts and void invoices,
// and Stripe makes no invoice for a one-time payment.
//
// Failed calls return an *APIError. A call is sent up to three times when Stripe is busy or
// broken. An idempotency key keeps a repeated call from doing something twice, and an immediate
// cancellation that fails is a success if the subscription is canceled all the same.
package stripe

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-origo/origo/billing"
)

// Name is the BILLING_DRIVER value that selects the driver.
const Name = "stripe"

// Driver connects origo/billing to Stripe. List it in billing.Config.Drivers.
var Driver = billing.Driver{Name: Name, Open: open, Validate: validate, Deploy: deploy}

// Param sets a field of the form that creates a Checkout Session, for what origo/billing does
// not model. Nested fields are written with brackets, as in Stripe's documentation:
//
//	checkout, err := billing.For(user).NewSubscription("pro").
//		With(stripe.Param("allow_promotion_codes", "true")).
//		Checkout(ctx)
//
// The checkout fails for a field that the driver sets itself, such as customer. A customer who may
// change the quantity, with line_items[0][adjustable_quantity], does not change the one of
// billing.CompletedCheckout.
func Param(key, value string) billing.Extra {
	return billing.Extra{Driver: Name, Key: key, Value: value}
}

// The values of ?tax=.
const (
	taxAutomatic = "automatic"
	taxManaged   = "managed"
)

var keyPattern = regexp.MustCompile(`^(sk|rk)_(test|live)_[A-Za-z0-9_]+$`)

func parseURL(raw string) (key, tax string, err error) {
	bad := errors.New("BILLING_URL must be stripe://KEY or stripe://KEY@default?tax=automatic, where KEY is a secret or restricted key of Stripe that starts with sk_live_, rk_live_, sk_test_ or rk_test_")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != Name || strings.Trim(u.Path, "/") != "" || u.Fragment != "" {
		return "", "", bad
	}
	key = u.Host
	if u.User != nil {
		if _, hasPassword := u.User.Password(); hasPassword || u.Host != "default" {
			return "", "", bad
		}
		key = u.User.Username()
	}
	if !keyPattern.MatchString(key) {
		return "", "", bad
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", "", bad
	}
	for name, values := range query {
		tax = values[0]
		if name != "tax" || len(values) > 1 || tax != taxAutomatic && tax != taxManaged {
			return "", "", errors.New("BILLING_URL takes only ?tax=automatic or ?tax=managed")
		}
	}
	return key, tax, nil
}

// parseSecrets returns the signing secrets of the webhooks, two while one replaces the other.
func parseSecrets(list string) ([][]byte, error) {
	var secrets [][]byte
	for s := range strings.SplitSeq(list, ",") {
		s = strings.TrimSpace(s)
		if len(s) <= len("whsec_") || !strings.HasPrefix(s, "whsec_") {
			return nil, errors.New("BILLING_WEBHOOK_SECRET must be the signing secret of the webhook endpoint, which starts with whsec_, or two of them separated by a comma")
		}
		secrets = append(secrets, []byte(s))
	}
	return secrets, nil
}

func validate(rawURL, webhookSecret string) error {
	_, _, err := parseURL(rawURL)
	if webhookSecret == "" { // origo/billing reports it
		return err
	}
	_, secretErr := parseSecrets(webhookSecret)
	return errors.Join(err, secretErr)
}

func deploy(rawURL, env string) []string {
	key, _, err := parseURL(rawURL)
	if err != nil {
		return nil
	}
	production := env == "production"
	switch test := strings.Contains(key[:len("sk_test_")], "_test_"); {
	case test && (production || env == ""):
		return []string{"BILLING_URL has a test key of Stripe: nobody pays with it"}
	case !test && !production && env != "":
		return []string{"BILLING_URL has a live key of Stripe outside production: checkouts charge real cards"}
	}
	return nil
}

type provider struct {
	client
	tax     string
	secrets [][]byte
}

func open(rawURL, webhookSecret string) (billing.Provider, error) {
	p, err := newProvider(rawURL, webhookSecret)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func newProvider(rawURL, webhookSecret string) (*provider, error) {
	key, tax, err := parseURL(rawURL)
	if err != nil {
		return nil, err
	}
	secrets, err := parseSecrets(webhookSecret)
	if err != nil {
		return nil, err
	}
	return &provider{client: newClient(key), tax: tax, secrets: secrets}, nil
}

// CreateCustomer implements billing.Provider. Its idempotency key is new for each call: Stripe
// repeats the answer to a known key for a day, also a failure and also to an app that starts
// over with an empty database.
func (p *provider) CreateCustomer(ctx context.Context, c billing.Customer) (string, error) {
	form := url.Values{}
	if c.Email != "" {
		form.Set("email", c.Email)
	}
	if c.Name != "" {
		form.Set("name", c.Name)
	}
	var out struct {
		ID string `json:"id"`
	}
	err := p.post(ctx, "/v1/customers", form, &out)
	return out.ID, err
}

// UpdateCustomer implements billing.Provider. An empty value removes the one that Stripe has.
func (p *provider) UpdateCustomer(ctx context.Context, customerID string, c billing.Customer) error {
	err := p.post(ctx, customerPath(customerID), url.Values{"email": {c.Email}, "name": {c.Name}}, nil)
	if missing(err) { // Stripe names the ID in the path, not the customer, as the wrong parameter
		err = fmt.Errorf("%w: %s", err, unknownCustomer)
	}
	return err
}

func customerPath(id string) string { return "/v1/customers/" + url.PathEscape(id) }

// The metadata of a checkout, since its webhook does not say what was bought.
const (
	metaPrice    = "origo_price"
	metaQuantity = "origo_quantity"
)

// Checkout implements billing.Provider.
func (p *provider) Checkout(ctx context.Context, r billing.CheckoutRequest) (billing.Checkout, error) {
	quantity := strconv.Itoa(r.Quantity)
	form := url.Values{
		"mode":                           {"payment"},
		"customer":                       {r.CustomerID},
		"line_items[0][price]":           {r.Price},
		"line_items[0][quantity]":        {quantity},
		"success_url":                    {r.SuccessURL},
		"cancel_url":                     {r.CancelURL},
		"metadata[" + metaPrice + "]":    {r.Price},
		"metadata[" + metaQuantity + "]": {quantity},
	}
	if r.Subscription {
		form.Set("mode", "subscription")
	}
	if r.TrialDays > 0 {
		form.Set("subscription_data[trial_period_days]", strconv.Itoa(r.TrialDays))
	}
	if r.Reference != "" {
		form.Set("client_reference_id", r.Reference)
	}
	switch p.tax {
	case taxAutomatic:
		form.Set("automatic_tax[enabled]", "true")
		// The tax depends on the address, which the customer does not have before.
		form.Set("customer_update[address]", "auto")
	case taxManaged:
		form.Set("managed_payments[enabled]", "true")
	}
	for _, e := range r.Extra {
		if e.Driver != Name {
			continue
		}
		if form.Has(e.Key) {
			return billing.Checkout{}, errors.New("stripe: a Param of the checkout is set twice, or by the driver itself: " + strconv.Quote(e.Key))
		}
		form.Set(e.Key, e.Value)
	}
	var out billing.Checkout
	err := p.post(ctx, "/v1/checkout/sessions", form, &out)
	return out, err
}

// Portal implements billing.Provider.
func (p *provider) Portal(ctx context.Context, customerID, returnURL string) (billing.Portal, error) {
	var out billing.Portal
	err := p.post(ctx, "/v1/billing_portal/sessions", url.Values{"customer": {customerID}, "return_url": {returnURL}}, &out)
	if e, ok := errors.AsType[*APIError](err); ok && e.Status == http.StatusBadRequest && e.Code == "" {
		// Only Stripe's message, which APIError leaves out, says that there are no settings.
		err = fmt.Errorf("%w: are the settings of the customer portal saved in the Dashboard, for the mode of the key?", err)
	}
	return out, err
}

type subscription struct {
	ID                string `json:"id"`
	Status            string `json:"status"`
	Created           int64  `json:"created"`
	TrialEnd          *int64 `json:"trial_end"`
	CancelAt          *int64 `json:"cancel_at"`
	CancelAtPeriodEnd bool   `json:"cancel_at_period_end"`
	EndedAt           *int64 `json:"ended_at"`
	Items             struct {
		Data []struct {
			ID    string `json:"id"`
			Price struct {
				ID string `json:"id"`
			} `json:"price"`
			Quantity         *int64 `json:"quantity"`
			CurrentPeriodEnd int64  `json:"current_period_end"`
		} `json:"data"`
	} `json:"items"`
}

// Subscriptions implements billing.Provider.
func (p *provider) Subscriptions(ctx context.Context, customerID string) ([]billing.Subscription, error) {
	// Without status=all Stripe leaves out the canceled ones.
	form := url.Values{"status": {"all"}}
	list, err := all(ctx, &p.client, "/v1/subscriptions", customerID, form, func(s subscription) string { return s.ID })
	if err != nil {
		return nil, err
	}
	subs := make([]billing.Subscription, len(list))
	for i, s := range list {
		subs[i] = s.billing()
	}
	return subs, nil
}

func (s subscription) billing() billing.Subscription {
	sub := billing.Subscription{
		ID: s.ID, Status: status(s.Status), TrialEndsAt: date(s.TrialEnd), CreatedAt: time.Unix(s.Created, 0).UTC(),
	}
	var periodEnd int64
	for _, item := range s.Items.Data {
		sub.Prices = append(sub.Prices, item.Price.ID)
		periodEnd = max(periodEnd, item.CurrentPeriodEnd)
	}
	switch {
	case sub.Status == billing.StatusCanceled:
		sub.EndsAt = date(s.EndedAt)
	case s.CancelAt != nil: // the portal sets it alone in the flexible billing mode
		sub.EndsAt = date(s.CancelAt)
	case s.CancelAtPeriodEnd:
		sub.EndsAt = date(&periodEnd)
	}
	return sub
}

// status returns the state for billing. A state that Stripe adds later gives no access.
func status(s string) billing.Status {
	switch s {
	case "active":
		return billing.StatusActive
	case "trialing":
		return billing.StatusTrialing
	case "past_due":
		return billing.StatusPastDue
	case "unpaid":
		return billing.StatusUnpaid
	case "incomplete":
		return billing.StatusIncomplete
	case "paused":
		return billing.StatusPaused
	case "canceled", "incomplete_expired": // nothing revives either
		return billing.StatusCanceled
	}
	return billing.Status(s)
}

func date(unix *int64) *time.Time {
	if unix == nil {
		return nil
	}
	return new(time.Unix(*unix, 0).UTC())
}

func subscriptionPath(id string) string { return "/v1/subscriptions/" + url.PathEscape(id) }

// Cancel implements billing.Provider.
func (p *provider) Cancel(ctx context.Context, s billing.Subscription, now bool) error {
	if !now {
		return p.post(ctx, subscriptionPath(s.ID), url.Values{"cancel_at_period_end": {"true"}}, nil)
	}
	err := p.do(ctx, http.MethodDelete, subscriptionPath(s.ID), nil, nil)
	if err == nil || errors.Is(err, billing.ErrUnavailable) {
		return err
	}
	// A DELETE has no idempotency key: Stripe refuses the second one when only the answer to the
	// first was lost.
	if current, readErr := p.subscription(ctx, s.ID); readErr == nil && status(current.Status) == billing.StatusCanceled {
		return nil
	}
	return err
}

// Resume implements billing.Provider.
func (p *provider) Resume(ctx context.Context, s billing.Subscription) error {
	current, err := p.subscription(ctx, s.ID)
	if err != nil {
		return err
	}
	form := current.resume()
	if len(form) == 0 {
		return nil
	}
	return p.post(ctx, subscriptionPath(s.ID), form, nil)
}

func (p *provider) subscription(ctx context.Context, id string) (subscription, error) {
	var s subscription
	err := p.get(ctx, subscriptionPath(id), nil, &s)
	return s, err
}

// resume returns the fields that undo a cancellation, or none for a subscription without one.
// cancel_at comes with cancel_at_period_end, and Stripe takes only one of them.
func (s subscription) resume() url.Values {
	switch {
	case s.CancelAtPeriodEnd:
		return url.Values{"cancel_at_period_end": {"false"}}
	case s.CancelAt != nil:
		return url.Values{"cancel_at": {""}}
	}
	return url.Values{}
}

// Swap implements billing.Provider.
func (p *provider) Swap(ctx context.Context, s billing.Subscription, price string) error {
	current, err := p.subscription(ctx, s.ID)
	if err != nil {
		return err
	}
	form := current.resume()
	form.Set("payment_behavior", "error_if_incomplete")
	for i, item := range current.Items.Data {
		field := "items[" + strconv.Itoa(i) + "]"
		form.Set(field+"[id]", item.ID)
		if i > 0 {
			form.Set(field+"[deleted]", "true")
			continue
		}
		form.Set(field+"[price]", price)
		if item.Quantity != nil {
			form.Set(field+"[quantity]", strconv.FormatInt(*item.Quantity, 10))
		}
	}
	return p.post(ctx, subscriptionPath(s.ID), form, nil)
}

type invoice struct {
	ID        string `json:"id"`
	Customer  string `json:"customer"`
	Number    string `json:"number"`
	Status    string `json:"status"`
	Total     int64  `json:"total"`
	Currency  string `json:"currency"`
	Created   int64  `json:"created"`
	HostedURL string `json:"hosted_invoice_url"`
}

// hidden reports whether the invoice does not concern the customer, not yet or no more.
func (i invoice) hidden() bool { return i.Status == "draft" || i.Status == "void" }

// Invoices implements billing.Provider.
func (p *provider) Invoices(ctx context.Context, customerID string) ([]billing.Invoice, error) {
	list, err := all(ctx, &p.client, "/v1/invoices", customerID, url.Values{}, func(i invoice) string { return i.ID })
	if err != nil {
		return nil, err
	}
	invoices := make([]billing.Invoice, 0, len(list))
	for _, i := range slices.DeleteFunc(list, invoice.hidden) {
		invoices = append(invoices, billing.Invoice{
			ID: i.ID, Number: i.Number, Paid: i.Status == "paid", Total: i.Total,
			Currency: strings.ToUpper(i.Currency), CreatedAt: time.Unix(i.Created, 0).UTC(),
		})
	}
	return invoices, nil
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,255}$`)

// InvoiceURL implements billing.Provider.
func (p *provider) InvoiceURL(ctx context.Context, customerID, invoiceID string) (string, error) {
	if !idPattern.MatchString(invoiceID) { // it often comes from a request
		return "", billing.ErrInvoiceNotFound
	}
	var i invoice
	if err := p.get(ctx, "/v1/invoices/"+invoiceID, nil, &i); missing(err) {
		return "", billing.ErrInvoiceNotFound
	} else if err != nil {
		return "", err
	}
	if i.Customer != customerID || i.hidden() || i.HostedURL == "" {
		return "", billing.ErrInvoiceNotFound
	}
	return i.HostedURL, nil
}

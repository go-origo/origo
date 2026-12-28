package billing

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/web"
)

const (
	fakePath      = "/billing/fake/"
	fakeURL       = "http://localhost:8080"
	fakeSignature = "Billing-Signature"
	// fakePrice is what one of anything costs, in cents.
	fakePrice, fakeCurrency = 1000, "USD"
	// signatureAge is how old a webhook may be.
	signatureAge = 5 * time.Minute
	// deliveryTimeout bounds the webhook that a click on a page of the fake sends.
	deliveryTimeout = 30 * time.Second
)

// fake is the provider for development and tests. What happens at it happens in memory, and it
// tells the app with signed webhooks to the app's own route.
type fake struct {
	url    string
	secret []byte
	page   http.Handler

	// Set while the app is built.
	now     func() time.Time
	deliver func(http.Header, []byte) error
	restore func(ctx context.Context, customerID string) (appCopy, error)

	mu        sync.Mutex
	customers map[string]*fakeCustomer
	checkouts map[string]*fakeCheckout
}

type fakeCustomer struct {
	id        string
	subs      []*fakeSubscription // oldest first
	invoices  []Invoice
	checkout  string // the last one opened
	returnURL string // of the portal
	// seen is the version of the app's copy that subs know of.
	seen int64
}

type fakeSubscription struct {
	Subscription
	renews time.Time
}

// fakeCheckout is also in the URL of its page, as JSON, so that the process with the pages knows
// the checkouts that a command on the CLI or an earlier run of the app opened. It is not
// signed: whoever sees the page may pay.
type fakeCheckout struct {
	CheckoutRequest
	ID     string
	Status string `json:"-"` // empty while open, then paid or declined
	// Unsent is the event of Status until the app takes it.
	Unsent *fakeEvent `json:"-"`
}

// subscriptionID returns the ID of the subscription that the checkout starts.
func (k *fakeCheckout) subscriptionID() string { return "sub_" + strings.TrimPrefix(k.ID, "chk_") }

// NewFake returns the fake provider for billingtest.
func NewFake(channel.Key) Provider { return newFake("") }

func newFake(address string) *fake {
	f := &fake{
		url: strings.TrimSuffix(cmp.Or(address, fakeURL), "/"), secret: []byte(rand.Text()), now: time.Now,
		customers: map[string]*fakeCustomer{}, checkouts: map[string]*fakeCheckout{},
	}
	f.page = f.pages()
	return f
}

// attach connects the fake to the app that uses it.
func (f *fake) attach(app *core.App, st *state) {
	if clock, ok := app.AppValue(channel.ClockKey{}); ok {
		f.now = clock.(func() time.Time)
	}
	f.restore = st.copyOf
	f.deliver = func(header http.Header, body []byte) error { return deliver(app, st.webhook, header, body) }
}

// deliver sends a webhook to the route of the app without a connection.
func deliver(app *core.App, route string, header http.Header, body []byte) error {
	h, err := web.Handler(app)
	if err != nil {
		return err
	}
	if strings.HasPrefix(route, "/") { // otherwise the route names its host
		route = "localhost" + route
	}
	// The request is the provider's: it ends and is canceled apart from the one that pays.
	ctx, cancel := context.WithTimeout(context.Background(), deliveryTimeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+route, bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header = header
	w := &response{header: http.Header{}, status: http.StatusOK}
	h.ServeHTTP(w, r)
	if w.status >= 300 {
		return fmt.Errorf("billing: the webhook route of the app answered %d, see its log", w.status)
	}
	return nil
}

// response keeps the status of a response.
type response struct {
	header http.Header
	status int
	wrote  bool
}

func (w *response) Header() http.Header { return w.header }

func (w *response) WriteHeader(status int) {
	if !w.wrote && status >= 200 {
		w.status, w.wrote = status, true
	}
}

func (w *response) Write(b []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return len(b), nil
}

// OnWebhook replaces what sends the webhooks, for the contract suite of billingtest.
func (f *fake) OnWebhook(send func(http.Header, []byte) error) { f.deliver = send }

// CreateCustomer implements Provider.
func (f *fake) CreateCustomer(_ context.Context, c Customer) (string, error) {
	id := "cus_" + c.ID
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.customers[id] == nil {
		f.customers[id] = &fakeCustomer{id: id}
	}
	return id, nil
}

// UpdateCustomer implements Provider. No page of the fake shows the email or the name.
func (f *fake) UpdateCustomer(ctx context.Context, customerID string, _ Customer) error {
	_, err := f.known(ctx, customerID)
	defer f.mu.Unlock()
	return err
}

// customer returns the customer with f.mu locked, also when the call fails. The subscriptions
// come from the app's tables for a customer of an earlier run of the app, and when a command in
// another process, which has a fake of its own, changed them later.
func (f *fake) customer(ctx context.Context, id string) (*fakeCustomer, error) {
	if f.restore == nil {
		f.mu.Lock()
		return f.customers[id], nil
	}
	app, err := f.restore(ctx, id)
	f.mu.Lock()
	c := f.customers[id]
	if err != nil {
		return c, err
	}
	known := c != nil
	if !known {
		c = &fakeCustomer{id: id}
		f.customers[id] = c
	}
	later := app.Synced > c.seen
	// Not Synced: a read that f answers now is stored later, with a version up to SyncCount.
	c.seen = max(c.seen, app.SyncCount)
	if known && !later {
		return c, nil
	}
	old := c.subs
	c.subs = nil
	for _, s := range slices.Backward(app.Subs) {
		renews := f.now().AddDate(0, 1, 0)
		if end := cmp.Or(s.EndsAt, s.TrialEndsAt); end != nil && end.After(f.now()) {
			renews = *end
		} else if i := slices.IndexFunc(old, func(o *fakeSubscription) bool { return o.ID == s.ID }); i >= 0 {
			renews = old[i].renews
		}
		c.subs = append(c.subs, &fakeSubscription{s, renews})
	}
	return c, nil
}

var errFakeCustomer = errors.New("billing: the fake provider has no such customer")

// known is customer with an error for one the fake does not have.
func (f *fake) known(ctx context.Context, id string) (*fakeCustomer, error) {
	c, err := f.customer(ctx, id)
	if err == nil && c == nil {
		err = errFakeCustomer
	}
	return c, err
}

// Checkout implements Provider.
func (f *fake) Checkout(ctx context.Context, r CheckoutRequest) (Checkout, error) {
	c, err := f.known(ctx, r.CustomerID)
	defer f.mu.Unlock()
	if err != nil {
		return Checkout{}, err
	}
	k := &fakeCheckout{CheckoutRequest: r, ID: "chk_" + rand.Text()}
	page, err := channel.MarshalJSON(k)
	if err != nil {
		return Checkout{}, err
	}
	c.checkout, f.checkouts[k.ID] = k.ID, k
	return Checkout{ID: k.ID, URL: f.url + fakePath + "checkout/" + base64.RawURLEncoding.EncodeToString(page)}, nil
}

var errFakeCheckout = errors.New("billing: the fake provider has no such checkout: open a new one from the app")

// checkoutAt returns the checkout in the URL of its page. It also updates the customer, for
// Settle.
func (f *fake) checkoutAt(ctx context.Context, page string) (fakeCheckout, error) {
	var k fakeCheckout
	body, err := base64.RawURLEncoding.DecodeString(page)
	if err != nil || channel.UnmarshalJSON(body, &k) != nil || k.ID == "" {
		return k, errFakeCheckout
	}
	c, err := f.customer(ctx, k.CustomerID)
	defer f.mu.Unlock()
	if err != nil {
		return k, err
	}
	if c == nil {
		return k, errFakeCheckout
	}
	if f.checkouts[k.ID] == nil {
		if slices.ContainsFunc(c.subs, func(s *fakeSubscription) bool { return s.ID == k.subscriptionID() }) {
			k.Status = "paid"
		}
		f.checkouts[k.ID] = &k
	}
	return *f.checkouts[k.ID], nil
}

// Portal implements Provider.
func (f *fake) Portal(ctx context.Context, customerID, returnURL string) (Portal, error) {
	c, err := f.customer(ctx, customerID)
	defer f.mu.Unlock()
	if err != nil {
		return Portal{}, err
	}
	if c == nil {
		return Portal{}, errFakeCustomer
	}
	c.returnURL = returnURL
	return Portal{URL: f.url + portalPath(c.id)}, nil
}

func portalPath(customerID string) string { return fakePath + "portal/" + url.PathEscape(customerID) }

// Subscriptions implements Provider.
func (f *fake) Subscriptions(ctx context.Context, customerID string) ([]Subscription, error) {
	c, err := f.known(ctx, customerID)
	defer f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	subs := make([]Subscription, len(c.subs))
	for i, s := range c.subs {
		subs[i] = s.Subscription
	}
	return subs, nil
}

// find returns the subscription with an ID. It needs f.mu.
func (f *fake) find(id string) (*fakeSubscription, error) {
	for _, c := range f.customers {
		for _, s := range c.subs {
			if s.ID == id {
				return s, nil
			}
		}
	}
	return nil, errors.New("billing: the fake provider has no such subscription")
}

// edit changes a subscription that has not ended.
func (f *fake) edit(id string, change func(*fakeSubscription)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.find(id)
	if err != nil {
		return err
	}
	if s.at(f.now()).Ended() {
		return errors.New("billing: the subscription has ended")
	}
	change(s)
	return nil
}

func (s *fakeSubscription) at(now time.Time) Subscription {
	sub := s.Subscription
	sub.now = now
	return sub
}

// Cancel implements Provider.
func (f *fake) Cancel(_ context.Context, s Subscription, now bool) error {
	return f.edit(s.ID, func(s *fakeSubscription) {
		if now {
			s.end(f.now())
		} else {
			s.EndsAt = new(s.renews)
		}
	})
}

func (s *fakeSubscription) end(at time.Time) { s.Status, s.EndsAt = StatusCanceled, &at }

// Resume implements Provider.
func (f *fake) Resume(_ context.Context, s Subscription) error {
	return f.edit(s.ID, func(s *fakeSubscription) { s.EndsAt = nil })
}

// Swap implements Provider.
func (f *fake) Swap(_ context.Context, s Subscription, price string) error {
	return f.edit(s.ID, func(s *fakeSubscription) { s.Prices, s.EndsAt = []string{price}, nil })
}

// Invoices implements Provider.
func (f *fake) Invoices(ctx context.Context, customerID string) ([]Invoice, error) {
	c, err := f.known(ctx, customerID)
	defer f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	invoices := slices.Clone(c.invoices)
	slices.Reverse(invoices)
	return invoices, nil
}

// InvoiceURL implements Provider.
func (f *fake) InvoiceURL(ctx context.Context, customerID, invoiceID string) (string, error) {
	c, err := f.customer(ctx, customerID)
	defer f.mu.Unlock()
	if err != nil {
		return "", err
	}
	if c == nil || !slices.ContainsFunc(c.invoices, func(i Invoice) bool { return i.ID == invoiceID }) {
		return "", ErrInvoiceNotFound
	}
	return f.url + portalPath(c.id) + "#" + invoiceID, nil
}

// bill adds an invoice. It needs f.mu.
func (f *fake) bill(c *fakeCustomer, quantity int, paid bool) Invoice {
	i := Invoice{
		ID: "inv_" + rand.Text(), Number: fmt.Sprintf("FAKE-%04d", len(c.invoices)+1), Paid: paid,
		Total: int64(quantity) * fakePrice, Currency: fakeCurrency, CreatedAt: f.now(),
	}
	c.invoices = append(c.invoices, i)
	return i
}

// Settle pays or declines a checkout, the last one the customer opened when id is empty. When
// the app did not take the event, another call sends the same one again, as a provider does.
func (f *fake) Settle(customerID, id string, paid bool) error {
	status := "declined"
	if paid {
		status = "paid"
	}
	f.mu.Lock()
	if c := f.customers[customerID]; c != nil && id == "" {
		id = c.checkout
	}
	k := f.checkouts[id]
	if k == nil || k.Status != "" && (k.Status != status || k.Unsent == nil) {
		f.mu.Unlock()
		return errors.New("billing: there is no open checkout at the fake provider")
	}
	if k.Status == "" {
		e := newEvent("checkout.declined", k.CustomerID)
		if paid {
			e = newEvent("checkout.completed", k.CustomerID)
			e.Checkout = f.complete(k)
		}
		k.Status, k.Unsent = status, &e
	}
	e := *k.Unsent
	f.mu.Unlock()
	if err := f.send(e); err != nil {
		return err
	}
	f.mu.Lock()
	k.Unsent = nil
	f.mu.Unlock()
	return nil
}

// complete makes what a paid checkout sells. It needs f.mu.
func (f *fake) complete(k *fakeCheckout) *CompletedCheckout {
	c := f.customers[k.CustomerID]
	done := &CompletedCheckout{
		ID: k.ID, Price: k.Price, Subscription: k.Subscription, Quantity: k.Quantity,
		Reference: k.Reference, Currency: fakeCurrency,
	}
	if k.TrialDays == 0 {
		done.Total = f.bill(c, k.Quantity, true).Total
	}
	if k.Subscription {
		now := f.now()
		s := &fakeSubscription{Subscription: Subscription{
			ID: k.subscriptionID(), Status: StatusActive, Prices: []string{k.Price}, CreatedAt: now,
		}, renews: now.AddDate(0, 1, 0)}
		if k.TrialDays > 0 {
			s.renews = now.AddDate(0, 0, k.TrialDays)
			s.Status, s.TrialEndsAt = StatusTrialing, new(s.renews)
		}
		c.subs = append(c.subs, s)
	}
	return done
}

// simulated maps what can happen at the provider to the type of its event.
var simulated = map[string]string{
	"renew": "invoice.paid", "fail": "invoice.payment_failed", "end-trial": "subscription.updated",
	"cancel": "subscription.updated", "resume": "subscription.updated",
}

// Simulate makes something of simulated happen to a subscription of the customer, the newest
// one that has not ended when id is empty.
func (f *fake) Simulate(customerID, id, action string) error {
	event, ok := simulated[action]
	if !ok {
		return fmt.Errorf("billing: the fake provider can't %q", action)
	}
	f.mu.Lock()
	var s *fakeSubscription
	c := f.customers[customerID]
	if c != nil {
		for _, sub := range c.subs {
			if !sub.at(f.now()).Ended() && (id == "" || sub.ID == id) {
				s = sub
			}
		}
	}
	if s == nil {
		f.mu.Unlock()
		return errors.New("billing: the customer has no subscription at the fake provider")
	}
	now := f.now()
	switch action {
	case "renew":
		if s.EndsAt != nil {
			s.end(now)
			event = "subscription.deleted"
			break
		}
		s.renew(now)
		f.bill(c, 1, true)
	case "end-trial":
		s.TrialEndsAt = &now
		s.renew(now)
		f.bill(c, 1, true)
	case "fail":
		s.Status = StatusPastDue
		f.bill(c, 1, false)
	case "cancel":
		s.EndsAt = new(s.renews)
	case "resume":
		s.EndsAt = nil
	}
	f.mu.Unlock()
	return f.send(newEvent(event, customerID))
}

func (s *fakeSubscription) renew(now time.Time) {
	s.Status, s.renews = StatusActive, now.AddDate(0, 1, 0)
}

// fakeEvent is the body of a webhook.
type fakeEvent struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Customer string             `json:"customer"`
	Checkout *CompletedCheckout `json:"checkout,omitzero"`
}

func newEvent(kind, customerID string) fakeEvent {
	return fakeEvent{ID: "evt_" + rand.Text(), Type: kind, Customer: customerID}
}

func (f *fake) send(e fakeEvent) error {
	body, err := channel.MarshalJSON(e)
	if err != nil {
		return err
	}
	at := strconv.FormatInt(f.now().Unix(), 10)
	header := http.Header{"Content-Type": {"application/json"}}
	header.Set(fakeSignature, "t="+at+",v1="+hex.EncodeToString(f.sign(at, body)))
	return f.deliver(header, body)
}

func (f *fake) sign(at string, body []byte) []byte {
	mac := hmac.New(sha256.New, f.secret)
	mac.Write([]byte(at + "."))
	mac.Write(body)
	return mac.Sum(nil)
}

// Webhook implements Provider.
func (f *fake) Webhook(header http.Header, body []byte, now time.Time) (Event, error) {
	at, signature, _ := strings.Cut(strings.TrimPrefix(header.Get(fakeSignature), "t="), ",v1=")
	got, err := hex.DecodeString(signature)
	if err != nil || !hmac.Equal(got, f.sign(at, body)) {
		return Event{}, errors.New("the signature is not valid")
	}
	sent, err := strconv.ParseInt(at, 10, 64)
	if err != nil || now.Sub(time.Unix(sent, 0)).Abs() > signatureAge {
		return Event{}, errors.New("the signature is too old")
	}
	var e fakeEvent
	if err := channel.UnmarshalJSON(body, &e); err != nil {
		return Event{}, errors.New("the event is not valid JSON")
	}
	return Event{ID: e.ID, Type: e.Type, CustomerID: e.Customer, Checkout: e.Checkout, Payload: body}, nil
}

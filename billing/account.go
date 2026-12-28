package billing

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"slices"

	"github.com/go-origo/origo/core"
)

// Account is what a customer bought and can buy. For returns it.
//
// The methods that change something call the provider. Call them outside a db.Transaction,
// which a slow provider would hold open and whose rollback undoes nothing there.
type Account struct{ customer Customer }

// For returns the account of the user, or of whatever else pays.
func For(b Billable) Account { return Account{b.BillingCustomer()} }

func (a Account) state(ctx context.Context) (*state, error) {
	st, err := module.From(ctx)
	if err == nil && a.customer.ID == "" {
		err = errors.New("billing: BillingCustomer returned a Customer without an ID")
	}
	return st, err
}

// find returns the customer, or nil for one the app has not created at the provider.
func (a Account) find(ctx context.Context) (*state, *customer, error) {
	st, err := a.state(ctx)
	if err != nil {
		return nil, nil, err
	}
	c, err := st.findCustomer(ctx, "customer_id", a.customer.ID)
	return st, c, err
}

// ensure returns the customer, which it creates at the provider the first time.
func (a Account) ensure(ctx context.Context) (*state, *customer, error) {
	st, c, err := a.find(ctx)
	if c != nil || err != nil {
		return st, c, err
	}
	id, err := st.provider.CreateCustomer(ctx, a.customer)
	if err != nil {
		return nil, nil, err
	}
	c, err = st.addCustomer(ctx, a.customer, id)
	return st, c, err
}

// CustomerID returns the ID of the customer at the provider, for what only its own SDK
// offers. It creates the customer the first time.
func (a Account) CustomerID(ctx context.Context) (string, error) {
	_, c, err := a.ensure(ctx)
	if err != nil {
		return "", err
	}
	return c.ProviderID, nil
}

// SyncCustomerDetails gives the provider the email and the name that BillingCustomer returns
// now, for the invoices and the receipts. Call it after the user changed one of them, since the
// app does not do it by itself. It does nothing for a customer the app has not created at the
// provider yet.
func (a Account) SyncCustomerDetails(ctx context.Context) error {
	st, c, err := a.find(ctx)
	if err != nil || c == nil {
		return err
	}
	return st.provider.UpdateCustomer(ctx, c.ProviderID, a.customer)
}

// SubscriptionBuilder describes a subscription to sell. Its methods return a changed copy.
type SubscriptionBuilder struct {
	account  Account
	price    string
	trial    int
	extra    []Extra
	returnTo string
	multiple bool
}

// NewSubscription starts the sale of a subscription to price, a name of BILLING_PRICES.
func (a Account) NewSubscription(price string) SubscriptionBuilder {
	return SubscriptionBuilder{account: a, price: price}
}

// TrialDays starts the subscription with a trial of n days, also for a customer who had one
// before: the package documentation shows how to give it once.
func (b SubscriptionBuilder) TrialDays(n int) SubscriptionBuilder { b.trial = n; return b }

// With adds options that only one provider has, made by the package of its driver.
func (b SubscriptionBuilder) With(extra ...Extra) SubscriptionBuilder {
	b.extra = slices.Concat(b.extra, extra)
	return b
}

// AllowMultiple sells the subscription also to a customer who has one.
func (b SubscriptionBuilder) AllowMultiple() SubscriptionBuilder { b.multiple = true; return b }

// ReturnTo replaces BILLING_RETURN_URL for this checkout. Never take page from a request.
func (b SubscriptionBuilder) ReturnTo(page string) SubscriptionBuilder { b.returnTo = page; return b }

// Checkout opens the page where the customer subscribes. It returns ErrAlreadySubscribed when
// there is a subscription that has not ended, paid or not, unless AllowMultiple. It asks the
// provider, since the webhook of a payment can be late. Two checkouts open at the same time
// can both be paid: Cancel takes the ID of the one to end.
func (b SubscriptionBuilder) Checkout(ctx context.Context) (Checkout, error) {
	if b.trial < 0 {
		return Checkout{}, errors.New("billing: TrialDays must not be negative")
	}
	if !b.multiple {
		st, c, err := b.account.find(ctx)
		if err != nil {
			return Checkout{}, err
		}
		if c != nil {
			subs, err := st.sync(ctx, c)
			if err != nil {
				return Checkout{}, err
			}
			if slices.ContainsFunc(st.named(ctx, subs), Subscription.open) {
				return Checkout{}, ErrAlreadySubscribed
			}
		}
	}
	return b.account.checkout(ctx, b.price, b.returnTo, CheckoutRequest{
		Subscription: true, Quantity: 1, TrialDays: b.trial, Extra: b.extra,
	})
}

// PaymentBuilder describes a one-time payment. Its methods return a changed copy.
type PaymentBuilder struct {
	account   Account
	price     string
	quantity  int
	reference string
}

// NewPayment starts the sale of price, a name of BILLING_PRICES, for one payment.
func (a Account) NewPayment(price string) PaymentBuilder {
	return PaymentBuilder{account: a, price: price, quantity: 1}
}

// Quantity sells n of it instead of one.
func (b PaymentBuilder) Quantity(n int) PaymentBuilder { b.quantity = n; return b }

// Reference comes back in the event CheckoutCompleted, such as the ID of the order.
func (b PaymentBuilder) Reference(s string) PaymentBuilder { b.reference = s; return b }

// Checkout opens the page where the customer pays. CheckoutCompleted says when it is paid.
func (b PaymentBuilder) Checkout(ctx context.Context) (Checkout, error) {
	if b.quantity < 1 {
		return Checkout{}, errors.New("billing: Quantity must be at least 1")
	}
	return b.account.checkout(ctx, b.price, "", CheckoutRequest{Quantity: b.quantity, Reference: b.reference})
}

func (a Account) checkout(ctx context.Context, price, returnTo string, r CheckoutRequest) (Checkout, error) {
	st, err := a.state(ctx)
	if err != nil {
		return Checkout{}, err
	}
	if st.webhook == "" {
		return Checkout{}, errors.New(`billing: no route receives the webhooks: add a.Public().HTTP("POST /billing/webhook").Handler(billing.Webhook())`)
	}
	if r.Price, err = st.priceID(price); err != nil {
		return Checkout{}, err
	}
	if returnTo == "" {
		returnTo = st.cfg.ReturnURL
	} else if err := checkURL(returnTo); err != nil {
		return Checkout{}, errors.New("billing: ReturnTo needs an absolute http or https URL")
	}
	r.SuccessURL, r.CancelURL = withResult(returnTo, "success"), withResult(returnTo, "canceled")
	_, c, err := a.ensure(ctx)
	if err != nil {
		return Checkout{}, err
	}
	r.CustomerID = c.ProviderID
	return st.provider.Checkout(ctx, r)
}

// withResult adds ?checkout=result to page, or returns "" for none, as the fake allows.
func withResult(page, result string) string {
	u, err := url.Parse(page)
	if err != nil || page == "" {
		return ""
	}
	q := u.Query()
	q.Set("checkout", result)
	u.RawQuery = q.Encode()
	return u.String()
}

// Portal opens the provider's page where the customer manages cards, subscriptions and
// invoices.
func (a Account) Portal(ctx context.Context) (Portal, error) {
	st, c, err := a.ensure(ctx)
	if err != nil {
		return Portal{}, err
	}
	return st.provider.Portal(ctx, c.ProviderID, st.cfg.ReturnURL)
}

// Subscriptions returns the customer's subscriptions, newest first, the ended ones included.
// It reads the app's database, not the provider.
func (a Account) Subscriptions(ctx context.Context) ([]Subscription, error) {
	st, err := a.state(ctx)
	if err != nil {
		return nil, err
	}
	subs, err := st.stored(ctx, "customer_id", a.customer.ID)
	return st.named(ctx, subs), err
}

// named gives subs of the provider the names and the time that their methods use.
func (st *state) named(ctx context.Context, subs []Subscription) []Subscription {
	now := core.Now(ctx)
	out := slices.Clone(subs)
	for i := range out {
		s := &out[i]
		s.Prices = make([]string, len(subs[i].Prices))
		for j, id := range subs[i].Prices {
			s.Prices[j] = st.priceName(id)
		}
		s.now, s.keepPastDue = now, st.cfg.KeepPastDue
	}
	return out
}

// Subscription returns the subscription that gives access, or else the newest one, such as one
// past due or ended. It is nil for a customer who never had any.
func (a Account) Subscription(ctx context.Context) (*Subscription, error) {
	subs, err := a.Subscriptions(ctx)
	if err != nil || len(subs) == 0 {
		return nil, err
	}
	return &subs[max(0, slices.IndexFunc(subs, Subscription.valid))], nil
}

// Subscribed reports whether a subscription gives the customer access, one to any of prices if
// there are some: it is active, on trial, or canceled but in the period paid for. One past due
// counts only with Config.KeepPastDue.
func (a Account) Subscribed(ctx context.Context, prices ...string) (bool, error) {
	subs, err := a.Subscriptions(ctx)
	return slices.ContainsFunc(subs, func(s Subscription) bool { return s.valid() && s.matches(prices) }), err
}

// Swap moves the subscription to price, a name of BILLING_PRICES. It also undoes a Cancel. A
// customer with several subscriptions needs from, the price or the Subscription.ID of the one
// to move. It returns ErrPaymentDeclined when the provider asks for a payment at once and does
// not get it.
func (a Account) Swap(ctx context.Context, price string, from ...string) error {
	return a.change(ctx, from, Subscription.open, func(st *state, s Subscription) error {
		id, err := st.priceID(price)
		if err != nil {
			return err
		}
		return st.provider.Swap(ctx, s, id)
	})
}

// Cancel ends the subscription with the period paid for; until then it still gives access. A
// customer with several subscriptions needs which, the price or the Subscription.ID of the one
// to cancel. Only the ID tells two of the same price apart.
func (a Account) Cancel(ctx context.Context, which ...string) error {
	return a.change(ctx, which, func(s Subscription) bool { return s.open() && !s.Canceled() }, func(st *state, s Subscription) error {
		return st.provider.Cancel(ctx, s, false)
	})
}

// CancelNow ends the subscription at once, as Cancel does later.
func (a Account) CancelNow(ctx context.Context, which ...string) error {
	return a.change(ctx, which, func(s Subscription) bool { return !s.Ended() }, func(st *state, s Subscription) error {
		return st.provider.Cancel(ctx, s, true)
	})
}

// Resume undoes a Cancel while the subscription is in its grace period. which is as for Cancel.
func (a Account) Resume(ctx context.Context, which ...string) error {
	return a.change(ctx, which, Subscription.OnGracePeriod, func(st *state, s Subscription) error {
		return st.provider.Resume(ctx, s)
	})
}

// change runs do on the subscription for which can is true, limited to the prices and IDs of which
// if there are some. It decides on what the provider says now, since the app's copy can be late,
// and keeps the copy up to date.
func (a Account) change(ctx context.Context, which []string, can func(Subscription) bool, do func(*state, Subscription) error) error {
	st, c, err := a.find(ctx)
	if err != nil {
		return err
	}
	if c == nil {
		return ErrNoSubscription
	}
	subs, err := st.sync(ctx, c)
	if err != nil {
		return err
	}
	found := -1
	for i, s := range st.named(ctx, subs) {
		if !can(s) || !s.matches(which) && !slices.Contains(which, s.ID) {
			continue
		}
		if found >= 0 {
			return errors.New("billing: the customer has several subscriptions: pass the price of the one to change, or its ID when the price is the same")
		}
		found = i
	}
	if found < 0 {
		return ErrNoSubscription
	}
	if err := do(st, subs[found]); err != nil {
		return err
	}
	if _, err := st.sync(ctx, c); err != nil {
		// The change is made: an error would say it is not. The webhook brings the copy.
		slog.WarnContext(ctx, "billing: a subscription was changed, but not copied from the provider yet", "error", err)
	}
	return nil
}

// Invoices returns the customer's invoices from the provider, newest first.
func (a Account) Invoices(ctx context.Context) ([]Invoice, error) {
	st, c, err := a.find(ctx)
	if err != nil || c == nil {
		return []Invoice{}, err
	}
	return st.provider.Invoices(ctx, c.ProviderID)
}

// InvoiceURL returns the provider's page of an invoice, or ErrInvoiceNotFound for one the
// customer does not have.
func (a Account) InvoiceURL(ctx context.Context, id string) (string, error) {
	st, c, err := a.find(ctx)
	if err != nil {
		return "", err
	}
	if c == nil {
		return "", ErrInvoiceNotFound
	}
	return st.provider.InvoiceURL(ctx, c.ProviderID, id)
}

// Sync copies the customer's subscriptions from the provider now. The page after the checkout
// can call it, when the browser may arrive before the webhook.
func (a Account) Sync(ctx context.Context) error {
	st, c, err := a.find(ctx)
	if err != nil || c == nil {
		return err
	}
	_, err = st.sync(ctx, c)
	return err
}

package billing

import (
	"context"
	"net/http"
	"time"

	"github.com/go-origo/origo/internal/drivers"
)

// Driver opens the provider of an app. Driver packages export one; importing them adds it to
// Config.Drivers.
type Driver struct {
	// Name is the BILLING_DRIVER value that selects the driver.
	Name string
	// Open returns the provider at url without connecting. Its error names the variable that is
	// wrong, BILLING_URL or BILLING_WEBHOOK_SECRET, and must not quote its value.
	Open func(url, webhookSecret string) (Provider, error)
	// Validate checks url and webhookSecret, which may be empty, without side effects, for
	// env:check. Its error is as that of Open. It may be nil.
	Validate func(url, webhookSecret string) error
	// Deploy reports what is wrong with url in the environment env, the APP_ENV of the app,
	// for deploy:check: such as a test key in production. Its messages must not quote url. It
	// may be nil.
	Deploy func(url, env string) []string
}

// RegisterDriver adds d to the Config.Drivers of every app of the program, and returns d. A
// driver package calls it, so that importing the package is enough:
//
//	var Driver = billing.RegisterDriver(billing.Driver{...})
func RegisterDriver(d Driver) Driver {
	return drivers.Register(d, func(c *Config) *[]Driver { return &c.Drivers })
}

// Provider is a payment provider. Every ID and price is the provider's own: the names of
// BILLING_PRICES never reach it. Its errors never hold a key, an email or the body of a
// response, and wrap ErrUnavailable when the provider does not answer.
type Provider interface {
	// CreateCustomer returns the ID of a new customer. Concurrent calls for the same
	// Customer.ID may return different ones: the app uses only one of them.
	CreateCustomer(ctx context.Context, c Customer) (id string, err error)
	// UpdateCustomer replaces the email and the name of the customer with those of c, also
	// with empty ones, and fails for a customer it does not know.
	UpdateCustomer(ctx context.Context, customerID string, c Customer) error
	// Checkout opens a page where the customer pays.
	Checkout(ctx context.Context, r CheckoutRequest) (Checkout, error)
	// Portal opens a page where the customer manages cards, subscriptions and invoices.
	Portal(ctx context.Context, customerID, returnURL string) (Portal, error)
	// Subscriptions returns every subscription of the customer as it is now, the ended ones
	// included, or none for a customer deleted at the provider. The app replaces its copy with
	// the result, so a customer the provider does not know, such as with the key of another
	// account, must be an error: none would take away what the customer paid for.
	Subscriptions(ctx context.Context, customerID string) ([]Subscription, error)
	// Cancel ends the subscription with the period paid for, or at once.
	Cancel(ctx context.Context, s Subscription, now bool) error
	// Resume undoes a Cancel at the end of the period.
	Resume(ctx context.Context, s Subscription) error
	// Swap moves the subscription to price, and undoes a Cancel at the end of the period. When
	// the customer has to pay for it at once and can't, it returns ErrPaymentDeclined and
	// changes nothing.
	Swap(ctx context.Context, s Subscription, price string) error
	// Invoices returns the customer's invoices, newest first, with the same error for a customer
	// it does not know.
	Invoices(ctx context.Context, customerID string) ([]Invoice, error)
	// InvoiceURL returns the page of an invoice, or ErrInvoiceNotFound for one the customer
	// does not have.
	InvoiceURL(ctx context.Context, customerID, invoiceID string) (string, error)
	// Webhook verifies the signature of body, exactly as it arrived, and its age at now,
	// and says what happened. It calls nobody.
	Webhook(header http.Header, body []byte, now time.Time) (Event, error)
}

// Customer is who pays, as the app knows it.
type Customer struct {
	// ID never changes and is never given to another customer, such as the primary key of
	// the user. When models of two types pay, such as users and teams, the key alone would
	// give team 1 the subscriptions and invoices of user 1: add a prefix to the ID of the
	// teams, such as "team:1". A customer whose ID changes loses the subscriptions in the app.
	ID string
	// Email and Name are copied when the customer is created at the provider.
	// Account.SyncCustomerDetails copies them again.
	Email, Name string
}

// CheckoutRequest describes a checkout to a Provider. The provider fails with ErrUnsupported
// for what it can't do.
type CheckoutRequest struct {
	CustomerID string
	Price      string
	// Subscription is false for a payment.
	Subscription bool
	Quantity     int
	// TrialDays is 0 for no trial.
	TrialDays int
	// Reference comes back in the CompletedCheckout.
	Reference string
	// SuccessURL and CancelURL are where the customer goes afterwards.
	SuccessURL, CancelURL string
	// Extra holds options of one provider. A provider ignores those of the others.
	Extra []Extra
}

// Extra is an option that only one provider has. The package of its driver makes it.
type Extra struct{ Driver, Key, Value string }

// Checkout is a page where the customer pays: send the browser to URL.
type Checkout struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

// Portal is a page where the customer manages the subscription: send the browser to URL.
type Portal struct {
	URL string `json:"url"`
}

// Invoice is an invoice of the provider.
type Invoice struct {
	ID string `json:"id"`
	// Number is the one printed on the invoice.
	Number string `json:"number"`
	Paid   bool   `json:"paid"`
	// Total is in the smallest unit of Currency, such as cents.
	Total int64 `json:"total"`
	// Currency is an ISO 4217 code in upper case, such as EUR.
	Currency  string    `json:"currency"`
	CreatedAt time.Time `json:"created_at"`
}

// Event is what a webhook of the provider says happened. It never writes the state of a
// subscription, only says whose to read again.
type Event struct {
	// ID identifies the event, also when the provider sends it again.
	ID, Type string
	// CustomerID is empty for an event without a customer.
	CustomerID string
	// Checkout is set when a checkout is complete and paid, or needs no payment yet because
	// of a trial. Its Customer is ignored.
	Checkout *CompletedCheckout
	// Payload is the event as the provider sent it.
	Payload []byte
}

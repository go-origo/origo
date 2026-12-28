package billing

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
)

const (
	// CheckoutCompleted is dispatched once for each checkout that is paid, or that needs no
	// payment yet because of a trial. Deliver what was bought in its listener.
	CheckoutCompleted core.Event[CompletedCheckout] = "billing.checkout_completed"
	// WebhookReceived is dispatched once for each event of the provider, after the
	// subscriptions are up to date, for what this package does not cover. Events of
	// customers the app does not know, and checkouts without a customer, are left out.
	WebhookReceived core.Event[WebhookEvent] = "billing.webhook_received"
)

// CompletedCheckout is the payload of CheckoutCompleted.
type CompletedCheckout struct {
	// ID is the ID Checkout returned.
	ID string `json:"id"`
	// Customer is the Customer.ID of who paid.
	Customer string `json:"customer"`
	// Price is a name of BILLING_PRICES.
	Price string `json:"price"`
	// Subscription is false for a payment.
	Subscription bool `json:"subscription"`
	Quantity     int  `json:"quantity"`
	// Reference is what the payment was given.
	Reference string `json:"reference"`
	// Total is what was paid, in the smallest unit of Currency, such as cents. It is 0 when a
	// trial starts.
	Total int64 `json:"total"`
	// Currency is an ISO 4217 code in upper case, such as EUR.
	Currency string `json:"currency"`
}

// WebhookEvent is the payload of WebhookReceived.
type WebhookEvent struct {
	ID string `json:"id"`
	// Type is the provider's name of the event.
	Type string `json:"type"`
	// Customer is the Customer.ID it is about, or empty for an event without a customer.
	Customer string `json:"customer"`
	// Payload is the event as the provider sent it. A queued listener keeps it in the
	// database, in plain text.
	Payload []byte `json:"payload"`
}

// maxWebhook is the largest body of a webhook.
const maxWebhook = 1 << 20

// webhook is a type so that Billing recognizes its route.
type webhook struct{}

// Webhook receives the webhooks of the provider. Its route is public, since the signature
// protects it:
//
//	a.Public().HTTP("POST /billing/webhook").Handler(billing.Webhook())
//
// It answers 400 without a valid signature, and 200 also to an event it had before or of a
// customer it does not know, such as one of another app on the same account. A complete checkout
// of such a customer, or of none, is not delivered but logged as a warning, since after a restore
// of the database it can be a payment that nobody hears about. The order in which events arrive
// does not matter: each one makes the app read the subscriptions again. An answer of 500 or 503
// makes the provider send the event again.
func Webhook() http.Handler { return webhook{} }

// ServeHTTP implements http.Handler.
func (webhook) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	status, level := http.StatusOK, slog.LevelWarn
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhook))
	if err != nil {
		status = http.StatusBadRequest
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			status = http.StatusRequestEntityTooLarge
		}
	} else if err = receive(r.Context(), r.Header, body); err != nil {
		switch {
		case errors.Is(err, errRefused):
			status = http.StatusBadRequest
		case errors.Is(err, ErrUnavailable):
			status = http.StatusServiceUnavailable
		default:
			status, level = http.StatusInternalServerError, slog.LevelError
		}
	}
	if err != nil {
		slog.Log(r.Context(), level, "billing: a webhook failed", "status", status, "error", err)
	}
	http.Error(w, http.StatusText(status), status)
}

// errRefused marks a webhook without a valid signature.
var errRefused = errors.New("billing: the webhook is not from the provider")

func receive(ctx context.Context, header http.Header, body []byte) error {
	st, err := module.From(ctx)
	if err != nil {
		return err
	}
	event, err := st.provider.Webhook(header, body, core.Now(ctx))
	if err != nil {
		return fmt.Errorf("%w: %w", errRefused, err)
	}
	if event.ID == "" {
		return errors.New("billing: the provider sent an event without an ID")
	}
	received := WebhookEvent{ID: event.ID, Type: event.Type, Payload: event.Payload}
	var c *customer
	var version int64
	var subs []Subscription
	if event.CustomerID != "" {
		if c, err = st.findCustomer(ctx, "provider_id", event.CustomerID); err != nil {
			return err
		}
	}
	switch {
	case c != nil:
		received.Customer = c.CustomerID
		if version, subs, err = st.fetch(ctx, c); err != nil {
			return err
		}
	case event.Checkout != nil:
		// Also without a customer: the app opens every checkout for one.
		slog.WarnContext(ctx, "billing: a checkout is complete at the provider for a customer the app does not know: nothing was delivered",
			"event", event.ID, "checkout", event.Checkout.ID, "customer", event.CustomerID)
		return nil
	case event.CustomerID != "":
		return nil
	}
	return db.Transaction(ctx, func(ctx context.Context) error {
		isNew, err := st.record(ctx, event.ID, event.Type)
		if err != nil {
			return err
		}
		if c != nil {
			// Also for a repeated event: this read can be later than the first one's.
			if err := st.store(ctx, c, version, subs); err != nil {
				return err
			}
		}
		if !isNew {
			return nil
		}
		if err := st.complete(ctx, event.Checkout, received.Customer); err != nil {
			return err
		}
		return WebhookReceived.Dispatch(ctx, received)
	})
}

// complete dispatches CheckoutCompleted for a checkout that no event completed before.
func (st *state) complete(ctx context.Context, checkout *CompletedCheckout, customer string) error {
	if checkout == nil {
		return nil
	}
	isNew, err := st.record(ctx, "checkout/"+checkout.ID, "checkout")
	if err != nil || !isNew {
		return err
	}
	done := *checkout
	done.Customer, done.Price = customer, st.priceName(done.Price)
	return CheckoutCompleted.Dispatch(ctx, done)
}

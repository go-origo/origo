package billing

import (
	"errors"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// The errors commands return without declaring them, as they do a validation error: every
// channel shows their message.
var (
	// ErrAlreadySubscribed is returned by a subscription checkout of a customer who has a
	// subscription: 409, already_subscribed. AllowMultiple turns it off.
	ErrAlreadySubscribed error = &refusal{core.CategoryConflict, "already_subscribed", "There is already a subscription."}
	// ErrNoSubscription is returned by Swap, Cancel, CancelNow and Resume when the customer
	// has no subscription they can change: 409, no_subscription.
	ErrNoSubscription error = &refusal{core.CategoryConflict, "no_subscription", "There is no subscription to change."}
	// ErrPaymentDeclined is returned by Swap when the new price must be paid at once and the
	// customer's card is declined, or needs a confirmation: 409, payment_declined.
	ErrPaymentDeclined error = &refusal{core.CategoryConflict, "payment_declined", "The payment was declined, and nothing was changed."}
	// ErrInvoiceNotFound is returned by InvoiceURL for an invoice the customer does not
	// have: 404, invoice_not_found.
	ErrInvoiceNotFound error = &refusal{core.CategoryNotFound, "invoice_not_found", "The invoice does not exist."}
	// ErrUnavailable is returned when the provider does not answer: 503,
	// billing_unavailable.
	ErrUnavailable error = &refusal{core.CategoryUnavailable, "billing_unavailable", "The payment provider is not available. Try again later."}
)

// ErrUnsupported is returned by a Provider for what it can't do, such as a trial set by the
// checkout. It is a mistake in the app, so clients see an internal error.
var ErrUnsupported = errors.New("billing: the provider does not support this")

type refusal struct {
	category      core.Category
	code, message string
}

// Error returns the message.
func (r *refusal) Error() string { return r.message }

// Unwrap returns the public error of origo that the channels show.
func (r *refusal) Unwrap() error {
	return core.ChannelError(channel.Key{}, r.category, r.code, r.message)
}

// paymentRequired is the kind of SubscriptionRequired: 402 on HTTP, forbidden for a client
// that does not know it.
var paymentRequired = core.ErrKind{Name: "payment_required", Base: core.CategoryForbidden, HTTP: 402}

// SubscriptionRequired is returned when a command needs a subscription the user does not
// have.
type SubscriptionRequired struct {
	core.ErrOf[SubscriptionRequired] `message:"A subscription is required."`
}

// Kind returns the kind of the error: payment_required, 402 on HTTP.
func (SubscriptionRequired) Kind() core.ErrKind { return paymentRequired }

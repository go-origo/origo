package sms

import (
	"errors"
	"regexp"
	"slices"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

var (
	// ErrInvalidNumber is returned for a phone number that Normalize refuses and, along with
	// ErrDelivery and ErrRejected, for one that the provider says is not valid or takes no
	// text messages. Clients see it as invalid input, 400 on HTTP, with the code
	// invalid_phone_number.
	ErrInvalidNumber = errors.New("sms: invalid phone number")
	// ErrInvalidMessage is returned for an empty text or a malformed sender.
	ErrInvalidMessage = errors.New("sms: invalid message")
	// ErrMissingFrom is returned when nothing says who a message comes from: neither
	// From, SMS_FROM nor the provider's own setting in SMS_URL.
	ErrMissingFrom = errors.New("sms: message has no sender")
	// ErrUnknownSender is returned when Use names a sender not in Config.Senders.
	ErrUnknownSender = errors.New("sms: unknown sender")
	// ErrDelivery is returned when a transport fails to deliver a message. Unless it is
	// also ErrUnauthorized or ErrRejected, clients see that text messages are not
	// available, 503 on HTTP, with the code sms_unavailable.
	ErrDelivery = errors.New("sms: delivery failed")
	// ErrUnauthorized is returned, along with ErrDelivery, when the provider refuses the
	// credentials.
	ErrUnauthorized = errors.New("sms: provider rejected the credentials")
	// ErrRateLimited is returned, along with ErrDelivery, when the provider throttles
	// the app or has too many messages of the sender waiting. Retry later.
	ErrRateLimited = errors.New("sms: provider rate limit exceeded")
	// ErrRejected is returned, along with ErrDelivery, when the provider refuses the
	// message, such as one to a number that opted out.
	ErrRejected = errors.New("sms: provider rejected the message")
	// ErrUnconfirmed is returned, along with ErrDelivery, when the answer of a provider
	// without idempotency keys, such as Twilio, was lost or is a server error: the message may
	// have been sent, and sending it again could deliver it twice.
	ErrUnconfirmed = errors.New("sms: the message may have been sent")
)

// Error wraps a failure with its kind, one of the errors of this package. It never quotes
// a phone number, a text or a credential.
type Error struct {
	Kind error
	// Detail describes the failure. Empty is the text of Kind and Err.
	Detail string
	// Code is the provider's own error code, such as Twilio's 21610 for a recipient who
	// opted out, or "".
	Code string
	Err  error
	// Wait is how long the provider asked to wait before another send, with a Retry-After
	// header, or 0. A driver sets it together with ErrRateLimited.
	Wait time.Duration
}

var numberPattern = regexp.MustCompile(`\+[0-9][0-9 ().-]{5,}[0-9]`)

// Error describes the failure, with "[number]" in place of a phone number that a custom
// Transport let through, since the text ends up in logs and in the jobs table.
func (e *Error) Error() string {
	return numberPattern.ReplaceAllLiteralString(e.text(), "[number]")
}

func (e *Error) text() string {
	switch {
	case e.Detail != "":
		return "sms: " + e.Detail
	case e.Kind != nil && e.Err != nil:
		return e.Kind.Error() + ": " + e.Err.Error()
	case e.Kind != nil:
		return e.Kind.Error()
	case e.Err != nil:
		return "sms: " + e.Err.Error()
	}
	return "sms: failed"
}

var (
	publicInvalid = core.ChannelError(channel.Key{}, core.CategoryInvalid, "invalid_phone_number",
		"The phone number must be one that receives text messages, with its country code, such as +15555550123.")
	publicUnavailable = core.ChannelError(channel.Key{}, core.CategoryUnavailable, "sms_unavailable",
		"Text messages are not available. Try again later.")
)

// Unwrap lets errors.Is and errors.As match Kind and the underlying cause, and channels find
// the public error.
func (e *Error) Unwrap() []error {
	var errs []error
	if e.Kind != nil {
		errs = append(errs, e.Kind)
	}
	if e.Err != nil {
		errs = append(errs, e.Err)
	}
	switch {
	case errors.Is(e.Kind, ErrInvalidNumber) || errors.Is(e.Err, ErrInvalidNumber):
		errs = append(errs, publicInvalid)
	case e.unavailable():
		errs = append(errs, publicUnavailable)
	}
	return errs
}

// unavailable reports a failure of the provider, not of the message or the configuration.
func (e *Error) unavailable() bool {
	return errors.Is(e.Kind, ErrDelivery) && !errors.Is(e.Err, ErrUnauthorized) && !errors.Is(e.Err, ErrRejected)
}

// permanentKinds are the failures that sending the same message again repeats, and
// ErrUnconfirmed, after which it could arrive twice.
var permanentKinds = []error{
	ErrInvalidNumber, ErrInvalidMessage, ErrMissingFrom, ErrUnknownSender, ErrUnauthorized, ErrRejected, ErrUnconfirmed,
}

// Permanent reports whether the message must not be sent again, so that origo/queue gives
// up a queued one at once.
func (e *Error) Permanent() bool {
	return slices.ContainsFunc(permanentKinds, func(kind error) bool { return errors.Is(e, kind) })
}

// rateLimitWait is the wait after a rate limit whose provider does not say how long.
const rateLimitWait = time.Minute

// RetryAfter returns how long to wait before sending the message again, for which origo/queue
// puts off a queued one without using up an attempt. For ErrRateLimited it is Wait or, without
// it, a minute: a sender whose queue is full can take hours to send what waits. Else it is what
// a RetryAfter method of the cause returns, or 0.
func (e *Error) RetryAfter() time.Duration {
	limited := errors.Is(e, ErrRateLimited)
	if limited && e.Wait > 0 {
		return e.Wait
	}
	if cause, ok := errors.AsType[interface {
		error
		RetryAfter() time.Duration
	}](e.Err); ok && cause.RetryAfter() > 0 {
		return cause.RetryAfter()
	}
	if limited {
		return rateLimitWait
	}
	return 0
}

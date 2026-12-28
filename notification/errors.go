package notification

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-origo/origo/core"
)

var (
	// ErrUnknownChannel is returned for a message whose channel is not in Config.Channels,
	// and for a Route that names a channel the app does not have.
	ErrUnknownChannel = errors.New("notification: unknown channel")
	// ErrInvalid is returned for a nil user, a malformed address, and a message its channel
	// can't send.
	ErrInvalid = errors.New("notification: invalid notification")
	// ErrDelivery is returned when a channel fails to deliver a message.
	ErrDelivery = errors.New("notification: delivery failed")
	// ErrRejected is returned, along with ErrDelivery, when the receiver of a webhook refuses
	// the message: sending it again would fail again. The function of NewChannel can return it
	// too.
	ErrRejected = errors.New("notification: the message was rejected")
	// ErrRateLimited is returned, along with ErrDelivery, when the receiver of a webhook asks
	// to slow down. The function of NewChannel can return it in an Error, with Wait.
	ErrRateLimited = errors.New("notification: rate limit exceeded")
)

// DeliveryFailed is matched by an Error that is not Permanent, for a command to declare and
// so show to its clients:
//
//	func Invite(ctx context.Context, in InviteInput) (core.NoOutput, core.Err[notification.DeliveryFailed])
//
// Clients of a command that does not declare it see an internal error.
type DeliveryFailed struct {
	core.Unavailable[DeliveryFailed] `message:"the notification could not be delivered"`
}

// Error is the failure of one notification on one channel. It never quotes a webhook URL.
type Error struct {
	// Kind is one of the Err values, or nil when the method Messages or the mail failed.
	Kind error
	// Delivery says what failed. Its Channel is "" when the user is invalid or the
	// notification returned the error.
	Delivery
	Detail string
	// Wait is how long the receiver asked to wait before another try, or 0.
	Wait time.Duration
	Err  error
}

// Error returns a sanitized description of the failure.
func (e *Error) Error() string {
	s := "notification"
	if e.Channel != "" {
		s += " (" + e.Channel + ")"
	}
	if e.Notification != "" {
		s += " " + e.Notification
	}
	if e.Recipient != "" {
		s += fmt.Sprintf(" to %q", e.Recipient)
	}
	if e.Detail != "" {
		s += ": " + e.Detail
	}
	if e.Detail == "" && e.Err == nil && e.Kind != nil {
		s += ": " + strings.TrimPrefix(e.Kind.Error(), "notification: ")
	}
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

// Unwrap lets errors.Is and errors.AsType match Kind, the cause and DeliveryFailed.
func (e *Error) Unwrap() []error {
	out := make([]error, 0, 4)
	if e.Err != nil {
		out = append(out, e.Err)
	}
	if e.Kind != nil {
		out = append(out, e.Kind)
	}
	limited, rejected := errors.Is(e.Kind, ErrRateLimited), errors.Is(e.Kind, ErrRejected)
	if limited || rejected {
		out = append(out, ErrDelivery)
	}
	if (limited || errors.Is(e.Kind, ErrDelivery)) && !e.Permanent() {
		out = append(out, DeliveryFailed{})
	}
	return out
}

var permanentKinds = []error{ErrUnknownChannel, ErrInvalid, ErrRejected}

// Permanent reports whether sending the message again fails again, so that origo/queue gives
// up a queued one at once. For a failure of a channel, a Permanent method of the cause
// decides, as those of origo/mail and origo/sms have.
func (e *Error) Permanent() bool {
	return slices.Contains(permanentKinds, e.Kind) || permanent(e.Err)
}

// permanent walks what err wraps. Joined errors must all be permanent, since a retry may fix
// the others, unless ErrRejected is one of them.
func permanent(err error) bool {
	switch e := err.(type) {
	case interface{ Permanent() bool }:
		return e.Permanent()
	case interface{ Unwrap() error }:
		return permanent(e.Unwrap())
	case interface{ Unwrap() []error }:
		errs := e.Unwrap()
		return slices.Contains(errs, ErrRejected) ||
			len(errs) > 0 && !slices.ContainsFunc(errs, func(err error) bool { return !permanent(err) })
	}
	return slices.Contains(permanentKinds, err)
}

// RetryAfter returns how long to wait before sending the message again, for which origo/queue
// puts off a queued one without using up an attempt: Wait, or what a RetryAfter method of the
// cause returns, or 0.
func (e *Error) RetryAfter() time.Duration {
	if e.Wait > 0 {
		return e.Wait
	}
	if cause, ok := errors.AsType[interface {
		error
		RetryAfter() time.Duration
	}](e.Err); ok {
		return max(cause.RetryAfter(), 0)
	}
	return 0
}

// SendError is returned by Send when a notification failed on some channel.
type SendError struct {
	// Sent lists the deliveries that succeeded. It is empty when a message could not be
	// built, since then nothing is sent.
	Sent []Delivery
	// Failed has an error for each delivery that failed.
	Failed []*Error
}

// Error joins the text of the failures, one per line.
func (e *SendError) Error() string {
	return errors.Join(e.Unwrap()...).Error()
}

// Unwrap returns the failures.
func (e *SendError) Unwrap() []error {
	out := make([]error, len(e.Failed))
	for i, f := range e.Failed {
		out[i] = f
	}
	return out
}

// complete returns err as an *Error about d, of the given kind when it has none.
func complete(d Delivery, err, kind error) *Error {
	e := &Error{Err: err}
	if inner, ok := err.(*Error); ok {
		c := *inner
		e = &c
	}
	if e.Kind == nil {
		e.Kind = kind
	}
	e.Delivery = d
	return e
}

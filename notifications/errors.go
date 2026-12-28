package notifications

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-origo/origo/core"
)

var (
	// ErrUnknownChannel is returned when Via or Route names a channel the app does not have.
	ErrUnknownChannel = errors.New("notifications: unknown channel")
	// ErrNoRoute is returned when a recipient has no address for a channel.
	ErrNoRoute = errors.New("notifications: the recipient has no route")
	// ErrUnsupported is returned when a notification lacks the method of a channel, such
	// as ToMail.
	ErrUnsupported = errors.New("notifications: the notification does not support the channel")
	// ErrNotQueueable is returned by Queued for a channel of Config.Channels that is not a
	// QueueableChannel.
	ErrNotQueueable = errors.New("notifications: the channel can't be queued")
	// ErrInvalid is returned for a nil recipient, a malformed key or URL, and a message its
	// channel can't send.
	ErrInvalid = errors.New("notifications: invalid notification")
	// ErrDelivery is returned when a channel fails to deliver a message.
	ErrDelivery = errors.New("notifications: delivery failed")
	// ErrRejected is returned, along with ErrDelivery, when a webhook or Slack refuses the
	// message: sending it again would fail again.
	ErrRejected = errors.New("notifications: the message was rejected")
	// ErrRateLimited is returned, along with ErrDelivery, when a webhook or Slack asks to
	// slow down.
	ErrRateLimited = errors.New("notifications: rate limit exceeded")
)

// The failures an Error matches, for a command to declare and so show to its clients:
//
//	func Invite(ctx context.Context, in InviteInput) (core.NoOutput, core.Err[notifications.DeliveryFailed])
//
// Clients of a command that declares none see an internal error.
type (
	// InvalidNotification is matched by every kind of Error but ErrDelivery, and by
	// ErrRejected.
	InvalidNotification struct {
		core.Invalid[InvalidNotification] `message:"the notification can't be sent"`
	}
	// DeliveryFailed is matched by ErrDelivery, unless one of the others is.
	DeliveryFailed struct {
		core.Unavailable[DeliveryFailed] `message:"the notification could not be delivered"`
	}
	// RateLimited is matched by ErrRateLimited when the receiver said how long to wait.
	RateLimited struct {
		core.Limited[RateLimited] `message:"too many notifications"`
		// RetryAfter is in seconds.
		RetryAfter int `http:"header=Retry-After"`
	}
	// NotificationNotFound is returned when a recipient has no stored notification with
	// an ID.
	NotificationNotFound struct {
		core.NotFound[NotificationNotFound]
	}
)

// Error is the failure of one notification on one channel. It never quotes a webhook URL.
type Error struct {
	// Kind is one of the Err values, or nil when a method of the notification failed.
	Kind error
	// Channel is the channel, "" when the recipient itself is invalid.
	Channel string
	// Type is the type of the notification.
	Type string
	// Recipient is the key of the recipient, "" without one.
	Recipient string
	Detail    string
	// RetryAfter is how long a rate-limited channel asks to wait, or 0.
	RetryAfter time.Duration
	Err        error
}

// Error returns a sanitized description of the failure.
func (e *Error) Error() string {
	s := "notifications"
	if e.Channel != "" {
		s += " (" + e.Channel + ")"
	}
	if e.Type != "" {
		s += fmt.Sprintf(" %q", e.Type)
	}
	if e.Recipient != "" {
		s += fmt.Sprintf(" to %q", e.Recipient)
	}
	if e.Detail != "" {
		s += ": " + e.Detail
	}
	if e.Detail == "" && e.Err == nil && e.Kind != nil {
		s += ": " + strings.TrimPrefix(e.Kind.Error(), "notifications: ")
	}
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

// Unwrap lets errors.Is and errors.AsType match Kind, the cause and the failure of the
// error's category.
func (e *Error) Unwrap() []error {
	out := make([]error, 0, 3)
	if e.Err != nil {
		out = append(out, e.Err)
	}
	if e.Kind == nil {
		return out
	}
	out = append(out, e.Kind)
	// A channel of the app may use these two as the Kind.
	limited := errors.Is(e.Kind, ErrRateLimited)
	if limited || errors.Is(e.Kind, ErrRejected) {
		out = append(out, ErrDelivery)
	}
	switch {
	case !limited && !errors.Is(e.Kind, ErrDelivery), errors.Is(e.Err, ErrRejected):
		return append(out, InvalidNotification{})
	case e.RetryAfter > 0:
		secs := e.RetryAfter / time.Second
		if e.RetryAfter%time.Second > 0 {
			secs++
		}
		return append(out, RateLimited{RetryAfter: int(secs)})
	}
	return append(out, DeliveryFailed{})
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

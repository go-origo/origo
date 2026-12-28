package mail

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"
)

var (
	// ErrInvalidMessage is returned when a message has malformed addresses,
	// control characters (header injection), reserved headers, or empty content.
	ErrInvalidMessage = errors.New("mail: invalid message")
	// ErrNoRecipients is returned when a message has no To, Cc, or Bcc address.
	ErrNoRecipients = errors.New("mail: message has no recipients")
	// ErrMissingFrom is returned when neither the message nor Config.From sets a sender.
	ErrMissingFrom = errors.New("mail: message has no From address")
	// ErrAttachmentTooLarge is returned when attachments exceed Config.MaxAttachmentBytes.
	ErrAttachmentTooLarge = errors.New("mail: attachment exceeds maximum size")
	// ErrTemplate is returned when a template is missing or fails to execute.
	ErrTemplate = errors.New("mail: template error")
	// ErrUnknownMailer is returned when Use names a mailer not in Config.Mailers.
	ErrUnknownMailer = errors.New("mail: unknown mailer")
	// ErrDelivery is returned when a transport fails to deliver a message.
	ErrDelivery = errors.New("mail: delivery failed")
	// ErrUnauthorized is returned, along with ErrDelivery, when a provider
	// rejects the transport's credentials: a missing, invalid or restricted key.
	ErrUnauthorized = errors.New("mail: provider rejected the credentials")
	// ErrRateLimited is returned, along with ErrDelivery, when a provider
	// throttles the send or a sending quota is exhausted. Retry later.
	ErrRateLimited = errors.New("mail: provider rate limit exceeded")
	// ErrRejected is returned, along with ErrDelivery, when a provider refuses
	// the message itself, such as an unverified sender domain or recipient, or
	// when a provider driver finds the message outside the provider's limits
	// before sending it. A failover mailer still tries its next mailer.
	ErrRejected = errors.New("mail: provider rejected the message")
	// ErrSuppressed is returned, along with ErrDelivery and ErrRejected, when a
	// provider refuses the message because every recipient bounced before or
	// reported an email as spam. A failover mailer never tries another mailer with
	// it, which would write to them again.
	ErrSuppressed = fmt.Errorf("%w: every recipient is inactive", ErrRejected)
	// ErrIdempotencyConflict is returned, along with ErrDelivery, when a
	// provider refuses a send because its idempotency key belongs to a send
	// still in progress (retry later) or to a different message. A failover
	// mailer never tries another mailer with it: the first send may deliver.
	ErrIdempotencyConflict = errors.New("mail: idempotency key conflict")
)

// Error wraps a mail failure with its category without quoting credentials,
// raw URLs, or message bodies.
type Error struct {
	Kind   error
	Mailer string
	Op     string
	Detail string
	Err    error
	// Wait is how long the provider asked to wait before another send, such as with a
	// Retry-After header, or 0. A driver sets it together with ErrRateLimited.
	Wait time.Duration
}

// addressPattern finds the email addresses that providers quote in their messages.
var addressPattern = regexp.MustCompile(`(?:"[^"]*"|[^\s@<>()\[\]"'\x60,;:]+)@[\pL\pN.-]*[\pL\pN]`)

// Error returns a sanitized description of the failure, with "[address]" in place of each
// email address, since the text ends up in logs and in the jobs table.
func (e *Error) Error() string {
	return addressPattern.ReplaceAllLiteralString(e.text(), "[address]")
}

func (e *Error) text() string {
	var prefix string
	switch {
	case e.Mailer != "" && e.Op != "":
		prefix = fmt.Sprintf("mail (%s) %s", e.Mailer, e.Op)
	case e.Mailer != "":
		prefix = fmt.Sprintf("mail (%s)", e.Mailer)
	case e.Op != "":
		prefix = fmt.Sprintf("mail %s", e.Op)
	default:
		prefix = "mail"
	}
	switch {
	case e.Detail != "":
		return prefix + ": " + e.Detail
	case e.Kind != nil:
		return prefix + ": " + e.Kind.Error()
	case e.Err != nil:
		return prefix + ": " + e.Err.Error()
	default:
		return prefix
	}
}

// Unwrap lets errors.Is and errors.As match both Kind and the underlying cause.
func (e *Error) Unwrap() []error {
	switch {
	case e.Kind != nil && e.Err != nil:
		return []error{e.Kind, e.Err}
	case e.Kind != nil:
		return []error{e.Kind}
	case e.Err != nil:
		return []error{e.Err}
	default:
		return nil
	}
}

// permanentKinds are the failures that sending the same message again repeats: the
// message itself, the configuration, and a provider's refusal of either.
var permanentKinds = []error{
	ErrInvalidMessage, ErrNoRecipients, ErrMissingFrom, ErrAttachmentTooLarge, ErrTemplate,
	ErrUnknownMailer, ErrUnauthorized, ErrRejected,
}

// Permanent reports whether sending the message again fails again, so that origo/queue
// gives up a queued email at once. A failover is permanent when each of its mailers is. When
// Err wraps an error with a Permanent method of its own, that one decides, such as for the
// credentials that origo/mail/ses could not fetch.
func (e *Error) Permanent() bool {
	if all, ok := errors.AsType[failures](e); ok {
		return !slices.ContainsFunc(all, func(f *Error) bool { return !f.Permanent() })
	}
	if cause, ok := errors.AsType[interface {
		error
		Permanent() bool
	}](e.Err); ok {
		return cause.Permanent()
	}
	return slices.ContainsFunc(permanentKinds, func(kind error) bool { return errors.Is(e, kind) })
}

// RetryAfter returns how long to wait before sending the message again, for which origo/queue
// puts off a queued email without using up an attempt. It is Wait for ErrRateLimited, else what
// a RetryAfter method of the cause returns, or 0. For a failover it is the shortest wait of its
// mailers, and 0 when one that did not ask to wait may work now.
func (e *Error) RetryAfter() time.Duration {
	if all, ok := errors.AsType[failures](e); ok {
		var shortest time.Duration
		for _, f := range all {
			if f.Permanent() {
				continue
			}
			wait := f.RetryAfter()
			if wait == 0 {
				return 0
			}
			if shortest == 0 || wait < shortest {
				shortest = wait
			}
		}
		return shortest
	}
	if e.Wait > 0 && errors.Is(e, ErrRateLimited) {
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

// failures are those of the mailers of a failover, in order.
type failures []*Error

func (f failures) Error() string { return errors.Join(f.Unwrap()...).Error() }

func (f failures) Unwrap() []error {
	errs := make([]error, len(f))
	for i, e := range f {
		errs[i] = e
	}
	return errs
}

func fail(kind error, mailer, op, detail string, err error) error {
	return &Error{Kind: kind, Mailer: mailer, Op: op, Detail: detail, Err: err}
}

package mail

import (
	"context"
	"errors"
	"time"
)

type failoverTransport struct {
	names []string
	chain []Transport
	// timeout caps each mailer, so that one that hangs leaves time for the next.
	timeout time.Duration
}

func (f *failoverTransport) Send(ctx context.Context, msg Message) error {
	return f.send(ctx, msg, nil)
}

func (f *failoverTransport) SendMailable(ctx context.Context, msg Message, m Mailable) error {
	return f.send(ctx, msg, m)
}

// deliver sends msg through tr within timeout. A failover transport applies it
// to each of its mailers instead.
func deliver(ctx context.Context, tr Transport, timeout time.Duration, msg Message, m Mailable) error {
	if _, ok := tr.(*failoverTransport); !ok && timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if mt, ok := tr.(MailableTransport); ok && m != nil {
		return mt.SendMailable(ctx, msg, m)
	}
	return tr.Send(ctx, msg)
}

func (f *failoverTransport) send(ctx context.Context, msg Message, m Mailable) error {
	var errs failures
	for i, tr := range f.chain {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := deliver(ctx, tr, f.timeout, msg, m)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
		// Never retry message validation errors on another mailer, nor a send
		// another request with the same idempotency key may still deliver, nor one
		// to people who reported the app as spam.
		if errors.Is(err, ErrInvalidMessage) || errors.Is(err, ErrNoRecipients) || errors.Is(err, ErrMissingFrom) || errors.Is(err, ErrAttachmentTooLarge) || errors.Is(err, ErrIdempotencyConflict) || errors.Is(err, ErrSuppressed) {
			return err
		}
		errs = append(errs, &Error{Kind: ErrDelivery, Mailer: f.names[i], Op: "send", Err: err})
	}
	return fail(ErrDelivery, Failover, "send", "all failover mailers failed", errs)
}

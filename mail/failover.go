package mail

import (
	"context"
	"errors"
)

type failoverTransport struct {
	names []string
	chain []Transport
}

func (f *failoverTransport) Send(ctx context.Context, msg Message) error {
	return f.send(ctx, msg, nil)
}

func (f *failoverTransport) SendMailable(ctx context.Context, msg Message, m Mailable) error {
	return f.send(ctx, msg, m)
}

func (f *failoverTransport) send(ctx context.Context, msg Message, m Mailable) error {
	var errs []error
	for i, tr := range f.chain {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		if mt, ok := tr.(MailableTransport); ok && m != nil {
			err = mt.SendMailable(ctx, msg, m)
		} else {
			err = tr.Send(ctx, msg)
		}
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
		// Never retry message validation errors on another mailer, nor a send
		// another request with the same idempotency key may still deliver.
		if errors.Is(err, ErrInvalidMessage) || errors.Is(err, ErrNoRecipients) || errors.Is(err, ErrMissingFrom) || errors.Is(err, ErrAttachmentTooLarge) || errors.Is(err, ErrIdempotencyConflict) {
			return err
		}
		errs = append(errs, fail(ErrDelivery, f.names[i], "send", "", err))
	}
	return fail(ErrDelivery, Failover, "send", "all failover mailers failed", errors.Join(errs...))
}

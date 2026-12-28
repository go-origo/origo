package notifications

import (
	"context"
	"encoding/json/jsontext"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mail/resend"
)

// Queued is a message ready to be sent later to one recipient on one channel, the input of
// Deliver. It holds the address of the recipient, but no DefaultRoute URL.
type Queued struct {
	ID        string         `json:"id" validate:"required"`
	Type      string         `json:"type" validate:"required"`
	Channel   string         `json:"channel" validate:"required"`
	Recipient string         `json:"recipient,omitzero"`
	Message   jsontext.Value `json:"message"`
}

// Queued builds and checks the messages as Send does, without sending them, one for each
// recipient and channel, so that a background job sends and retries each on its own: see
// the package documentation. It returns all of them or, on an error, none.
func (p Pending) Queued(ctx context.Context, n Notification) ([]Queued, error) {
	st, all, err := p.prepare(ctx, n, true)
	if err != nil {
		return nil, err
	}
	out := make([]Queued, len(all))
	for i, r := range all {
		data, err := channel.MarshalJSON(r.message)
		if err != nil {
			return nil, &SendError{Failed: []*Error{describeError(r.Delivery, &Error{Kind: ErrInvalid, Detail: "encode the message", Err: err}, nil)}}
		}
		out[i] = Queued{ID: r.ID, Type: r.Type, Channel: r.Channel, Recipient: r.Recipient, Message: data}
		if f := st.cfg.fake; f != nil {
			f.Prepared(r.ID, r.to, r.n)
		}
	}
	return out, nil
}

// Deliver is a command that sends a Queued message. As a job of origo/queue, it is given
// up at once when the message can't be sent or its receiver refuses it, runs later without
// using up an attempt when the receiver says how long to wait, and is retried otherwise.
//
//origo:ignore unregistered
func Deliver(ctx context.Context, in Queued) (core.NoOutput, core.Err2[InvalidNotification, RateLimited]) {
	st, err := module.From(ctx)
	if err != nil {
		return core.NoOutput{}, err
	}
	d := Delivery{ID: in.ID, Type: in.Type, Channel: in.Channel, Recipient: in.Recipient}
	r, err := st.queued(d, in.Message)
	if err != nil {
		return core.NoOutput{}, st.fail(ctx, d, err)
	}
	if err := st.run(ctx, r); err != nil {
		return core.NoOutput{}, err
	}
	return core.NoOutput{}, nil
}

func (st *state) queued(d Delivery, data jsontext.Value) (ready, error) {
	r := ready{Delivery: d, message: data}
	if c, ok := st.cfg.Channels[d.Channel]; ok {
		q, ok := c.(QueueableChannel)
		if !ok {
			return r, &Error{Kind: ErrNotQueueable}
		}
		r.send = func(ctx context.Context) error { return q.Deliver(ctx, data) }
		return r, nil
	}
	b, ok := builtins[d.Channel]
	if !ok {
		return r, st.unknown(d.Channel)
	}
	message, err := b.decode(data)
	if err != nil {
		return r, &Error{Kind: ErrInvalid, Detail: "decode the message", Err: err}
	}
	r.message = message
	r.send = func(ctx context.Context) error {
		if d.Channel == ChannelMail {
			// Only here: a Send has a new ID each time, and the app may have its own key.
			ctx = resend.WithIdempotencyKey(ctx, d.ID)
		}
		return b.deliver(ctx, st, d, message)
	}
	return r, nil
}

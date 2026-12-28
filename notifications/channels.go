package notifications

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mail"
)

// MailNotification is a Notification that ChannelMail sends with origo/mail.
type MailNotification interface {
	Notification
	// ToMail returns the email, without its recipient: the channel adds it.
	ToMail(ctx context.Context, notifiable any) (mail.Mailable, error)
}

// MailerNotification is a MailNotification sent by a mailer of mail.Config.Mailers other
// than the default one.
type MailerNotification interface {
	MailNotification
	// Mailer returns the name of the mailer, or "" for the default one.
	Mailer() string
}

func prepareMail(ctx context.Context, _ *state, _ Delivery, to any, n Notification) (mail.Queued, error) {
	m, ok := n.(MailNotification)
	if !ok {
		return mail.Queued{}, unsupported(n, "ToMail")
	}
	r, err := RouteFor(ChannelMail, to)
	if err != nil {
		return mail.Queued{}, err
	}
	var addr mail.Address
	switch r := r.(type) {
	case string:
		addr = mail.Addr(r)
	case mail.Addresser:
		if isNil(r) {
			return mail.Queued{}, &Error{Kind: ErrNoRoute}
		}
		addr = r.MailAddress()
	default:
		return mail.Queued{}, invalid(fmt.Sprintf("the mail route must be a string or a mail.Addresser, not %T", r))
	}
	if addr.Email == "" {
		return mail.Queued{}, &Error{Kind: ErrNoRoute}
	}
	msg, err := m.ToMail(ctx, to)
	if err != nil {
		return mail.Queued{}, err
	}
	p := mail.To(addr)
	if named, ok := n.(MailerNotification); ok {
		p = p.Use(named.Mailer())
	}
	q, err := p.Queued(ctx, msg)
	return q, mailError(err)
}

func deliverMail(ctx context.Context, _ *state, _ Delivery, q mail.Queued) error {
	return mailError(mail.Use(q.Mailer).Send(ctx, q.Message))
}

// wrappedErr attaches a notifications sentinel to a provider error without duplicating text.
type wrappedErr struct {
	sentinel error
	cause    error
}

func (w wrappedErr) Error() string   { return w.cause.Error() }
func (w wrappedErr) Unwrap() []error { return []error{w.sentinel, w.cause} }

// mailError maps origo/mail failures to notifications categories so queued deliveries
// discard permanently rejected messages and surface provider rate limits consistently.
func mailError(err error) error {
	if err == nil {
		return nil
	}
	for _, k := range []error{mail.ErrInvalidMessage, mail.ErrNoRecipients, mail.ErrMissingFrom, mail.ErrAttachmentTooLarge, mail.ErrUnknownMailer} {
		if errors.Is(err, k) {
			return &Error{Kind: ErrInvalid, Err: err}
		}
	}
	if allMailRejected(err) {
		return &Error{Kind: ErrDelivery, Err: wrappedErr{ErrRejected, err}}
	}
	if errors.Is(err, mail.ErrRateLimited) {
		return &Error{Kind: ErrDelivery, Err: wrappedErr{ErrRateLimited, err}}
	}
	return err
}

// allMailRejected reports whether every failing mailer permanently rejected the message.
// A failover transport continues past a provider-specific ErrRejected, so a mixed
// failover with a transient failure on another mailer must stay retryable.
func allMailRejected(err error) bool {
	if !errors.Is(err, mail.ErrRejected) {
		return false
	}
	me, ok := errors.AsType[*mail.Error](err)
	if !ok {
		return true
	}
	// The error of a mailer holds that of its transport, which can be a failover again.
	if inner, ok := me.Err.(*mail.Error); ok {
		return allMailRejected(inner)
	}
	if joined, ok := me.Err.(interface{ Unwrap() []error }); ok && me.Mailer == mail.Failover {
		return !slices.ContainsFunc(joined.Unwrap(), func(e error) bool { return !allMailRejected(e) })
	}
	return true
}

// BroadcastNotification is a Notification that ChannelBroadcast sends to connected clients.
type BroadcastNotification interface {
	Notification
	// ToBroadcast returns the Data of the message, which must encode as JSON.
	ToBroadcast(ctx context.Context, notifiable any) (any, error)
}

// BroadcastMessage is what clients subscribed to Broadcast receive.
type BroadcastMessage struct {
	// ID is that of the notification in the database channel too, to mark it as read.
	ID        string         `json:"id"`
	Type      string         `json:"type"`
	Data      jsontext.Value `json:"data"`
	CreatedAt time.Time      `json:"created_at"`
}

// Broadcast is the event of ChannelBroadcast, keyed by the NotificationKey of the
// recipient. Without a subscription or a listener in the app, it reaches nobody.
var Broadcast = core.KeyedEvent[BroadcastMessage]("notifications.broadcast")

type broadcast struct {
	Key     string           `json:"key"`
	Message BroadcastMessage `json:"message"`
}

func prepareBroadcast(ctx context.Context, _ *state, d Delivery, to any, n Notification) (broadcast, error) {
	b, ok := n.(BroadcastNotification)
	if !ok {
		return broadcast{}, unsupported(n, "ToBroadcast")
	}
	key, err := keyRoute(ChannelBroadcast, to)
	if err != nil {
		return broadcast{}, err
	}
	data, err := toJSON(b.ToBroadcast(ctx, to))
	return broadcast{key, BroadcastMessage{d.ID, d.Type, data, core.Now(ctx).UTC()}}, err
}

func deliverBroadcast(ctx context.Context, _ *state, _ Delivery, b broadcast) error {
	if _, _, err := splitKey(b.Key); err != nil {
		return invalid(err.Error())
	}
	return Broadcast.Dispatch(ctx, b.Key, b.Message)
}

// keyRoute returns the checked key of a recipient on channel.
func keyRoute(name string, to any) (string, error) {
	r, err := RouteFor(name, to)
	if err != nil {
		return "", err
	}
	key, ok := r.(string)
	if !ok {
		return "", invalid(fmt.Sprintf("the route must be a key such as %q, not %T", "user:42", r))
	}
	if _, _, err := splitKey(key); err != nil {
		return "", invalid(err.Error())
	}
	return key, nil
}

func toJSON(v any, err error) (jsontext.Value, error) {
	if err != nil {
		return nil, err
	}
	data, err := channel.MarshalJSON(v)
	if err != nil {
		return nil, &Error{Kind: ErrInvalid, Detail: "encode the data", Err: err}
	}
	return data, nil
}

// LogNotification is a Notification with details for ChannelLog.
type LogNotification interface {
	Notification
	// ToLog returns what to log besides the type and the recipient. Leave secrets out.
	ToLog(ctx context.Context, notifiable any) map[string]any
}

type logMessage struct {
	Data map[string]any `json:"data,omitzero"`
}

func prepareLog(ctx context.Context, _ *state, _ Delivery, to any, n Notification) (logMessage, error) {
	if l, ok := n.(LogNotification); ok {
		return logMessage{l.ToLog(ctx, to)}, nil
	}
	return logMessage{}, nil
}

func deliverLog(ctx context.Context, st *state, d Delivery, m logMessage) error {
	args := []any{"id", d.ID, "type", d.Type, "recipient", d.Recipient}
	if m.Data != nil {
		args = append(args, "data", m.Data)
	}
	st.logger().InfoContext(ctx, "notification", args...)
	return nil
}

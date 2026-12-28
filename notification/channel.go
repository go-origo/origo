package notification

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mail"
)

// mailName is the channel of Messages.Mail, and its name for Route.
const mailName = "mail"

// Notifiable is a user of the channels that know people by a key: inbox and broadcast.
type Notifiable interface {
	// NotificationKey identifies the user among the records of every model, as Key returns
	// it: "user:42". Stored notifications belong to it, so don't change it.
	NotificationKey() string
}

// Key returns the NotificationKey of a record: Key("user", 42) is "user:42".
func Key(kind string, id any) string { return fmt.Sprintf("%s:%v", kind, id) }

// DefaultRoute is the address, for Route, of Config.SlackURL and Config.WebhookURL. A user
// without an address never falls back to them, or a message meant for one person would
// reach whoever reads that channel.
const DefaultRoute = "default"

// Channel sends the messages of one type. NewChannel makes one, and Config.Channels adds it
// to the app.
type Channel struct {
	name    string
	message reflect.Type
	address func(user any) (any, bool)
	convert func(target any) (any, bool)
	decode  func(to, message jsontext.Value) (any, any, error)
	send    func(ctx context.Context, to, message any) error
}

// Name returns the name of the channel, for Route.
func (c Channel) Name() string { return c.name }

// NewChannel returns a channel that sends the messages of type M among Messages.Channels:
//
//	var SMS = notification.NewChannel("sms",
//		func(u *models.User) string { return u.Phone },
//		func(ctx context.Context, to string, text sms.Text) error {
//			return sms.To(to).SendNow(ctx, text)
//		})
//
// The name has lower case letters, digits and _, starts with a letter and is at most 32
// bytes. Queued messages have it, so don't change it.
//
// route returns the address of a user, and its zero value skips the user. So does a user that
// is not a U, which can be an interface.
//
// send delivers one message, and DeliveryOf(ctx) says which. An error that has a method
// Permanent() bool, or matches ErrRejected, says when no retry can help, and one with
// RetryAfter() time.Duration, or an Error with Wait, how long a worker must wait. Errors must
// not quote secrets.
//
// The queue stores the address and the message as JSON. When their type has a method
// Validate(context.Context) error, Send calls it on each before it sends or queues anything.
func NewChannel[U any, A comparable, M any](name string, route func(user U) A, send func(ctx context.Context, to A, message M) error) Channel {
	c := Channel{
		name: name, message: reflect.TypeFor[M](),
		convert: func(target any) (any, bool) {
			if a, ok := target.(A); ok {
				return a, true
			}
			s, ok := target.(string)
			if t := reflect.TypeFor[A](); ok && t.Kind() == reflect.String {
				return reflect.ValueOf(s).Convert(t).Interface(), true
			}
			return nil, false
		},
		decode: func(to, message jsontext.Value) (any, any, error) {
			var a A
			var m M
			err := errors.Join(channel.UnmarshalJSON(to, &a), channel.UnmarshalJSON(message, &m))
			return a, m, err
		},
	}
	if route != nil {
		c.address = func(user any) (any, bool) {
			var zero A
			u, ok := as[U](user)
			if !ok {
				return nil, false
			}
			a := route(u)
			return a, a != zero
		}
	}
	if send != nil {
		c.send = func(ctx context.Context, to, message any) error { return send(ctx, to.(A), message.(M)) }
	}
	return c
}

// as returns v as a T. A value whose methods have pointer receivers, and a pointer to a T, are
// one too: a user must not be skipped for that.
func as[T any](v any) (T, bool) {
	if t, ok := v.(T); ok {
		return t, true
	}
	r := reflect.ValueOf(v)
	if r.Kind() == reflect.Pointer {
		t, ok := r.Elem().Interface().(T)
		return t, ok
	}
	p := reflect.New(r.Type())
	p.Elem().Set(r)
	t, ok := p.Interface().(T)
	return t, ok
}

// Delivery is one notification to one user on one channel.
type Delivery struct {
	// ID is that of the notification for its user: the same on every channel, and each time a
	// worker tries again.
	ID string `json:"id"`
	// Notification is the type of the notification, such as "notifications.InvoicePaid".
	Notification string `json:"notification"`
	Channel      string `json:"channel"`
	// Recipient is the NotificationKey of the user, "" for one without it.
	Recipient string `json:"recipient,omitzero"`
	// CreatedAt is when Send was called, by the clock of the app.
	CreatedAt time.Time `json:"created_at"`
}

type deliveryKey struct{}

// DeliveryOf returns what a channel is sending, in the function given to NewChannel and in
// Validate. Use its ID as the idempotency key of a provider.
func DeliveryOf(ctx context.Context) Delivery {
	d, _ := ctx.Value(deliveryKey{}).(Delivery)
	return d
}

func withDelivery(ctx context.Context, d Delivery) context.Context {
	return context.WithValue(ctx, deliveryKey{}, d)
}

// Recipient is an address on some channels, without a user. It is immutable.
type Recipient struct{ routes []route }

type route struct {
	channel string
	target  any
}

// Route starts a Recipient that the named channel reaches at address: an email address or a
// mail.Addresser for "mail", a Key for "inbox" and "broadcast", a URL or DefaultRoute for
// "slack" and "webhook". A notification for one takes a Recipient as its user, or any, which
// Send must then be told, as in Send[any](ctx, n, user, notification.Route(...)):
//
//	func (n Incident) Messages(ctx context.Context, _ notification.Recipient) (notification.Messages, error)
//
//	err := notification.Send(ctx, Incident{id},
//		notification.Route("mail", "ops@example.com").Route("slack", notification.DefaultRoute))
func Route(name string, address any) Recipient { return Recipient{}.Route(name, address) }

// Route adds a channel to r, or replaces its address.
func (r Recipient) Route(name string, address any) Recipient {
	routes := make([]route, 0, len(r.routes)+1)
	for _, old := range r.routes {
		if old.channel != name {
			routes = append(routes, old)
		}
	}
	return Recipient{append(routes, route{name, address})}
}

// addressOf returns the address of user on c, or false without one.
func (c Channel) addressOf(user any) (any, bool, error) {
	r, ok := as[Recipient](user)
	if !ok {
		if c.address == nil {
			return nil, false, nil
		}
		to, ok := c.address(user)
		return to, ok, nil
	}
	for _, route := range r.routes {
		if route.channel != c.name {
			continue
		}
		to, ok := c.convert(route.target)
		if !ok || reflect.ValueOf(to).IsZero() {
			return nil, false, &Error{Kind: ErrInvalid, Detail: fmt.Sprintf("a %T is not an address of this channel, or is empty", route.target)}
		}
		return to, true, nil
	}
	return nil, false, nil
}

// mailChannel sends the mail.Queued that prepareMail builds.
var mailChannel = func() Channel {
	c := NewChannel(mailName,
		func(u mail.Addresser) mail.Address { return withEmail(u.MailAddress()) },
		func(ctx context.Context, _ mail.Address, q mail.Queued) error {
			return mail.Use(q.Mailer).SendNow(ctx, q.Message)
		})
	c.convert = func(target any) (any, bool) {
		if s, ok := target.(string); ok {
			return mail.Addr(s), true
		}
		if isNil(target) {
			return nil, false
		}
		a, ok := as[mail.Addresser](target)
		if !ok {
			return nil, false
		}
		return withEmail(a.MailAddress()), true
	}
	return c
}()

// withEmail returns the zero Address for one that is only a name.
func withEmail(a mail.Address) mail.Address {
	if a.Email == "" {
		return mail.Address{}
	}
	return a
}

func prepareMail(ctx context.Context, d Delivery, to mail.Address, m Messages) (mail.Queued, error) {
	q, err := mail.To(to).Use(m.Mailer).Queued(ctx, m.Mail)
	if err != nil {
		if e, ok := errors.AsType[*mail.Error](err); ok && e.Permanent() {
			err = &Error{Kind: ErrInvalid, Err: err}
		}
		return q, err
	}
	if q.Message.ID == "" {
		q.Message.ID = d.ID
	}
	return q, nil
}

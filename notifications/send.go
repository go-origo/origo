package notifications

import (
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mail"
)

// Notification is what is sent. It also implements the interface of each channel it uses:
// MailNotification, DatabaseNotification, BroadcastNotification, WebhookNotification or
// SlackNotification.
type Notification interface {
	// Type names the notification in the database, events and errors, such as
	// "invoice.paid". Stored notifications keep it, so don't change it.
	Type() string
	// Via returns the channels to use for notifiable, the value given to Send. None sends
	// nothing, such as for a user who opted out.
	Via(ctx context.Context, notifiable any) []string
}

// Notifiable is a recipient of the database and broadcast channels.
type Notifiable interface {
	// NotificationKey identifies the recipient among those of every model, as Key returns
	// it: "user:42". Stored notifications belong to it, so don't change it.
	NotificationKey() string
}

// Router is a recipient that knows its address on a channel.
type Router interface {
	// NotificationRoute returns the address for channel, or nil for the usual one: a
	// string or a mail.Addresser for ChannelMail, a key for ChannelDatabase and
	// ChannelBroadcast, a URL or DefaultRoute for ChannelWebhook and ChannelSlack, and
	// what the channel expects for one of Config.Channels.
	NotificationRoute(channel string) any
}

// DefaultRoute is the route to Config.WebhookURL or Config.SlackURL:
//
//	err := notifications.Route(notifications.ChannelSlack, notifications.DefaultRoute).Send(ctx, n)
//
// A recipient without a route never falls back to them, or a message meant for one user
// would reach whoever reads that channel.
var DefaultRoute any = defaultRoute{}

type defaultRoute struct{}

// Key returns the NotificationKey of a record: Key("user", 42) is "user:42".
func Key(kind string, id any) string { return fmt.Sprintf("%s:%v", kind, id) }

// splitKey returns the parts of a key.
func splitKey(key string) (kind, id string, err error) {
	kind, id, _ = strings.Cut(key, ":")
	if kind == "" || id == "" || strings.ContainsFunc(key, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return "", "", errors.New(`the key of the recipient must have a kind and an ID, such as "user:42"`)
	}
	return kind, id, nil
}

func keyOf(notifiable any) string {
	if n, ok := notifiable.(Notifiable); ok {
		return n.NotificationKey()
	}
	return ""
}

// RouteFor returns the address of notifiable on the named channel, for the implementation of a
// Channel: what its NotificationRoute returns, else its mail address or key for the
// built-in channels that use them. Without one the error matches ErrNoRoute.
func RouteFor(name string, notifiable any) (any, error) {
	if r, ok := notifiable.(Router); ok {
		if v := r.NotificationRoute(name); v != nil && v != "" {
			return v, nil
		}
	}
	switch name {
	case ChannelMail:
		if a, ok := notifiable.(mail.Addresser); ok {
			return a, nil
		}
	case ChannelDatabase, ChannelBroadcast:
		if k := keyOf(notifiable); k != "" {
			return k, nil
		}
	}
	return nil, &Error{Kind: ErrNoRoute, Channel: name, Recipient: keyOf(notifiable), Detail: fmt.Sprintf("%T has no route", notifiable)}
}

func isNil(v any) bool {
	if v == nil {
		return true
	}
	switch r := reflect.ValueOf(v); r.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Func, reflect.Interface, reflect.Slice, reflect.Chan:
		return r.IsNil()
	default:
		return false
	}
}

// Channel delivers notifications in a way of its own. Config.Channels registers it.
type Channel interface {
	// Send delivers n to notifiable, whose address RouteFor returns. Check that n has the
	// method the channel needs, such as ToSMS, and fail with ErrUnsupported otherwise. Return
	// an error that matches ErrRejected when no retry can help, or an *Error of kind
	// ErrDelivery with RetryAfter to be called later. Errors must not quote secrets.
	Send(ctx context.Context, notifiable any, n Notification) error
}

// QueueableChannel is a Channel whose messages can be stored and sent later.
type QueueableChannel interface {
	Channel
	// Prepare returns the message to send, with its address. It is stored as JSON.
	Prepare(ctx context.Context, notifiable any, n Notification) (any, error)
	// Deliver sends the JSON of what Prepare returned.
	Deliver(ctx context.Context, message jsontext.Value) error
}

// Delivery is one notification to one recipient on one channel.
type Delivery struct {
	// ID is that of the notification for its recipient, the same on every channel.
	ID      string `json:"id"`
	Type    string `json:"type"`
	Channel string `json:"channel"`
	// Recipient is the NotificationKey, "" for a recipient without one.
	Recipient string `json:"recipient,omitzero"`
}

// Failure is a Delivery that failed.
type Failure struct {
	Delivery
	// Error is the text of the error.
	Error string `json:"error"`
}

// The events dispatched after each delivery, for metrics and alerts:
//
//	a.On(notifications.Failed).Command(ops.Alert)
//
// An error of a listener is logged. As every event, one dispatched in db.Transaction
// reaches its listeners after the commit, and none after a rollback. A queued delivery
// dispatches Failed for each attempt.
var (
	Sent   = core.Event[Delivery]("notifications.sent")
	Failed = core.Event[Failure]("notifications.failed")
)

// Pending builds a notification with its recipients. It is immutable: every method returns
// a new copy.
type Pending struct {
	to     []any
	via    []string
	hasVia bool
}

// To starts a Pending to notifiables.
func To(notifiables ...any) Pending { return Pending{}.To(notifiables...) }

// To adds recipients to p.
func (p Pending) To(notifiables ...any) Pending {
	p.to = slices.Concat(p.to, notifiables)
	return p
}

// Via sends p over channels, whatever the Via method of the notification returns. Calling
// Via with no channels suppresses delivery.
func (p Pending) Via(channels ...string) Pending {
	p.via = slices.Clone(channels)
	p.hasVia = true
	return p
}

// Send sends n to notifiable.
func Send(ctx context.Context, notifiable any, n Notification) error {
	return To(notifiable).Send(ctx, n)
}

// SendMany sends n to each of notifiables. It builds every message before it sends the
// first: for more than some hundreds, queue them in chunks.
func SendMany[R any](ctx context.Context, notifiables []R, n Notification) error {
	return toAll(notifiables).Send(ctx, n)
}

// QueuedMany is Pending.Queued for a slice of recipients.
func QueuedMany[R any](ctx context.Context, notifiables []R, n Notification) ([]Queued, error) {
	return toAll(notifiables).Queued(ctx, n)
}

func toAll[R any](notifiables []R) Pending {
	p := Pending{to: make([]any, len(notifiables))}
	for i, r := range notifiables {
		p.to[i] = r
	}
	return p
}

// AnonymousNotifiable is a recipient that is only an address on some channels. It is
// immutable.
type AnonymousNotifiable struct{ routes []route }

type route struct {
	channel string
	target  any
}

// Route starts an AnonymousNotifiable that the named channel reaches at target,
// as Router.NotificationRoute returns it.
func Route(name string, target any) AnonymousNotifiable {
	return AnonymousNotifiable{}.Route(name, target)
}

// Route adds a channel to a, or replaces its target.
func (a AnonymousNotifiable) Route(name string, target any) AnonymousNotifiable {
	a.routes = slices.DeleteFunc(slices.Clone(a.routes), func(r route) bool { return r.channel == name })
	a.routes = append(a.routes, route{name, target})
	return a
}

// NotificationRoute implements Router.
func (a AnonymousNotifiable) NotificationRoute(name string) any {
	for _, r := range a.routes {
		if r.channel == name {
			return r.target
		}
	}
	return nil
}

// Send sends n over the channels of a.
func (a AnonymousNotifiable) Send(ctx context.Context, n Notification) error {
	return To(a).Send(ctx, n)
}

// Queued is Pending.Queued for a.
func (a AnonymousNotifiable) Queued(ctx context.Context, n Notification) ([]Queued, error) {
	return To(a).Queued(ctx, n)
}

// builtin is a channel of this package. P is the message it sends, stored as JSON when
// queued.
type builtin struct {
	prepare func(ctx context.Context, st *state, d Delivery, to any, n Notification) (any, error)
	deliver func(ctx context.Context, st *state, d Delivery, message any) error
	decode  func(data jsontext.Value) (any, error)
}

func channelOf[P any](
	prepare func(ctx context.Context, st *state, d Delivery, to any, n Notification) (P, error),
	deliver func(ctx context.Context, st *state, d Delivery, message P) error,
) builtin {
	return builtin{
		prepare: func(ctx context.Context, st *state, d Delivery, to any, n Notification) (any, error) {
			return prepare(ctx, st, d, to, n)
		},
		deliver: func(ctx context.Context, st *state, d Delivery, message any) error {
			return deliver(ctx, st, d, message.(P))
		},
		decode: func(data jsontext.Value) (any, error) {
			var p P
			err := channel.UnmarshalJSON(data, &p)
			return p, err
		},
	}
}

var builtins map[string]builtin

func init() {
	builtins = map[string]builtin{
		ChannelMail:      channelOf(prepareMail, deliverMail),
		ChannelDatabase:  channelOf(prepareDatabase, deliverDatabase),
		ChannelBroadcast: channelOf(prepareBroadcast, deliverBroadcast),
		ChannelWebhook:   channelOf(prepareWebhook, deliverHTTP),
		ChannelSlack:     channelOf(prepareSlack, deliverHTTP),
		ChannelLog:       channelOf(prepareLog, deliverLog),
	}
}

// ready is a delivery whose message is built.
type ready struct {
	Delivery
	to      any
	n       Notification
	message any
	send    func(ctx context.Context) error
}

// Send builds the message of every recipient and channel, then sends them. Its error is a
// *SendError, but for one of the module itself. No recipient, or no channel, is no error.
func (p Pending) Send(ctx context.Context, n Notification) error {
	st, all, err := p.prepare(ctx, n, false)
	if err != nil {
		return err
	}
	var failed SendError
	for _, r := range all {
		// Send one after another; the queue is the way to send in parallel.
		if err := st.run(ctx, r); err != nil {
			failed.Failed = append(failed.Failed, err)
		} else {
			failed.Sent = append(failed.Sent, r.Delivery)
		}
	}
	if len(failed.Failed) > 0 {
		return &failed
	}
	return nil
}

// prepare builds the messages of p, all or none.
func (p Pending) prepare(ctx context.Context, n Notification, queued bool) (*state, []ready, error) {
	st, err := module.From(ctx)
	if err != nil {
		return nil, nil, err
	}
	if isNil(n) {
		return nil, nil, &SendError{Failed: []*Error{{Kind: ErrInvalid, Detail: "the notification is nil"}}}
	}
	typ := n.Type()
	if typ == "" {
		return nil, nil, &SendError{Failed: []*Error{{Kind: ErrInvalid, Detail: fmt.Sprintf("the Type of %T is empty", n)}}}
	}
	var out []ready
	var failed []*Error
	for _, to := range p.to {
		if isNil(to) {
			failed = append(failed, &Error{Kind: ErrInvalid, Type: typ, Detail: "a recipient is nil"})
			continue
		}
		var channels []string
		a, anonymous := to.(AnonymousNotifiable)
		switch {
		case p.hasVia:
			channels = p.via
		case anonymous:
			for _, r := range a.routes {
				channels = append(channels, r.channel)
			}
		default:
			channels = n.Via(ctx, to)
		}
		d := Delivery{ID: rand.Text(), Type: typ, Recipient: keyOf(to)}
		for i, c := range channels {
			if slices.Contains(channels[:i], c) {
				continue
			}
			d.Channel = c
			r, err := st.ready(ctx, d, to, n, queued)
			if err != nil {
				failed = append(failed, describeError(d, err, nil))
				continue
			}
			out = append(out, r)
		}
	}
	if len(failed) > 0 {
		return nil, nil, &SendError{Failed: failed}
	}
	return st, out, nil
}

func (st *state) unknown(name string) error {
	return &Error{Kind: ErrUnknownChannel, Detail: fmt.Sprintf("unknown channel %q (available: %s)", name, strings.Join(st.names(), ", "))}
}

func (st *state) ready(ctx context.Context, d Delivery, to any, n Notification, queued bool) (ready, error) {
	r := ready{Delivery: d, to: to, n: n}
	if c, ok := st.cfg.Channels[d.Channel]; ok {
		r.send = func(ctx context.Context) error { return c.Send(ctx, to, n) }
		if !queued {
			return r, nil
		}
		q, ok := c.(QueueableChannel)
		if !ok {
			return r, &Error{Kind: ErrNotQueueable, Detail: fmt.Sprintf("%T is not a QueueableChannel, so its messages can't be queued", c)}
		}
		var err error
		r.message, err = q.Prepare(ctx, to, n)
		return r, err
	}
	b, ok := builtins[d.Channel]
	if !ok {
		return r, st.unknown(d.Channel)
	}
	message, err := b.prepare(ctx, st, d, to, n)
	r.message = message
	r.send = func(ctx context.Context) error { return b.deliver(ctx, st, d, message) }
	return r, err
}

// run sends r and dispatches its event.
func (st *state) run(ctx context.Context, r ready) *Error {
	var err error
	if f := st.cfg.fake; f != nil {
		err = f.Deliver(ctx, r.Delivery, r.message, r.to, r.n)
	} else if err = ctx.Err(); err == nil {
		err = r.send(ctx)
	}
	if err != nil {
		return st.fail(ctx, r.Delivery, err)
	}
	ctx = context.WithoutCancel(ctx)
	st.listen(ctx, Sent.Name(), Sent.Dispatch(ctx, r.Delivery))
	return nil
}

// fail dispatches Failed, also when it is ctx that ended.
func (st *state) fail(ctx context.Context, d Delivery, err error) *Error {
	e := describeError(d, err, ErrDelivery)
	ctx = context.WithoutCancel(ctx)
	st.listen(ctx, Failed.Name(), Failed.Dispatch(ctx, Failure{d, e.Error()}))
	return e
}

func (st *state) listen(ctx context.Context, event string, err error) {
	if err != nil {
		st.logger().ErrorContext(ctx, "notifications: a listener failed", "event", event, "error", err)
	}
}

// describeError completes an *Error with d, or wraps err in one of the given kind. A
// sentinel inside err gives its kind.
func describeError(d Delivery, err, kind error) *Error {
	e := &Error{Kind: kind, Err: err}
	if inner, ok := err.(*Error); ok {
		c := *inner
		e = &c
		if e.Kind == nil {
			e.Kind = kind
		}
	} else {
		if inner, ok := errors.AsType[*Error](err); ok && inner.RetryAfter > 0 {
			e.RetryAfter = inner.RetryAfter
		}
		for _, k := range []error{ErrUnknownChannel, ErrNoRoute, ErrUnsupported, ErrNotQueueable, ErrInvalid} {
			if errors.Is(err, k) {
				e.Kind = k
			}
		}
	}
	e.Channel, e.Type, e.Recipient = d.Channel, d.Type, d.Recipient
	return e
}

func unsupported(n Notification, method string) error {
	return &Error{Kind: ErrUnsupported, Detail: fmt.Sprintf("%T has no method %s", n, method)}
}

func invalid(detail string) error { return &Error{Kind: ErrInvalid, Detail: detail} }

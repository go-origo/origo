package notification

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"uuid"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/notification/internal/seam"
)

// Notification is a type of the app that says something to a U, such as *models.User. It can
// also have the method of ShouldQueue.
type Notification[U any] interface {
	// Messages returns what to send to user, for all channels. Empty Messages send nothing,
	// such as to a user who opted out.
	Messages(ctx context.Context, user U) (Messages, error)
}

// Messages is what a notification says on each channel. A user without an address on a
// channel does not get its message.
type Messages struct {
	// Mail is the email, without its recipient. Its own ShouldQueue is not asked.
	Mail mail.Mailable
	// Mailer names the mailer of mail.Config.Mailers for Mail. Empty is the default one.
	Mailer string
	// Channels has at most one message for each channel of Config.Channels, found by its
	// type: slack.Message{...}, inbox.Message{...}.
	Channels []any
}

// Failure is a Delivery that failed.
type Failure struct {
	Delivery
	// Error is the text of the error.
	Error string `json:"error"`
}

// The events dispatched after each delivery, for metrics and alerts:
//
//	a.ON(notification.Failed).Command(ops.Alert)
//
// An error of a listener is logged. As every event, one dispatched in db.Transaction
// reaches its listeners after the commit, and none after a rollback. A queued delivery
// dispatches Failed for each attempt.
var (
	Sent   = core.Event[Delivery]("notification.sent")
	Failed = core.Event[Failure]("notification.failed")
)

// Send sends n to each of users, or leaves it to workers of origo/queue when n says so with
// ShouldQueue.
//
// It first builds and checks the message of every user and channel, and sends none if one
// can't be built. Then it sends them one after another, where one that fails does not stop
// the others, and returns a *SendError that lists both. It does not try again, and calling it
// again would repeat those that arrived: a notification with ShouldQueue is retried for each
// user and channel on its own.
//
// All the messages are in memory at once: for more than some hundreds of users, call Send in
// chunks.
func Send[U any](ctx context.Context, n Notification[U], users ...U) error {
	return deliver(ctx, n, users, true)
}

// SendNow is Send without the queue, also for a notification with ShouldQueue. It returns the
// errors of the channels, and does not wait for the transaction of ctx.
func SendNow[U any](ctx context.Context, n Notification[U], users ...U) error {
	return deliver(ctx, n, users, false)
}

func deliver[U any](ctx context.Context, n Notification[U], users []U, mayQueue bool) error {
	st, err := module.From(ctx)
	if err != nil {
		return err
	}
	if isNil(n) {
		return &SendError{Failed: []*Error{{Kind: ErrInvalid, Detail: "the notification is nil"}}}
	}
	var items []item
	var failed []*Error
	for _, user := range users {
		d := Delivery{ID: uuid.NewV7().String(), Notification: typeName(n), CreatedAt: core.Now(ctx).UTC()}
		if isNil(user) {
			failed = append(failed, complete(d, &Error{Kind: ErrInvalid, Detail: "a user is nil"}, nil))
			continue
		}
		if k, ok := as[Notifiable](user); ok {
			d.Recipient = k.NotificationKey()
		}
		m, err := n.Messages(ctx, user)
		if err != nil {
			failed = append(failed, complete(d, err, nil))
			continue
		}
		ready, errs := st.prepare(ctx, d, m, user)
		for i := range ready {
			ready[i].user, ready[i].notification = user, n
		}
		items, failed = append(items, ready...), append(failed, errs...)
	}
	if len(failed) > 0 {
		return &SendError{Failed: failed}
	}
	if q, ok := n.(ShouldQueue); mayQueue && ok && q.ShouldQueue() {
		return st.enqueue(ctx, items)
	}
	return st.sendAll(ctx, items)
}

func isNil(v any) bool {
	r := reflect.ValueOf(v)
	return !r.IsValid() || r.Kind() == reflect.Pointer && r.IsNil()
}

func typeName(v any) string { return strings.TrimPrefix(reflect.TypeOf(v).String(), "*") }

// item is a delivery whose message is built.
type item struct {
	Delivery
	channel            Channel
	to, message        any
	user, notification any // for the fake, nil in a worker
}

func (i item) seam() seam.Item {
	return seam.Item{Delivery: i.Delivery, User: i.user, Notification: i.notification, To: i.to, Message: i.message}
}

// check calls the Validate methods of the address and the message.
func (i item) check(ctx context.Context) error {
	ctx = withDelivery(ctx, i.Delivery)
	for _, v := range []any{i.to, i.message} {
		if v, ok := v.(interface{ Validate(context.Context) error }); ok {
			if err := v.Validate(ctx); err != nil {
				return complete(i.Delivery, err, ErrInvalid)
			}
		}
	}
	return nil
}

// prepare builds and checks the messages of one user.
func (st *state) prepare(ctx context.Context, d Delivery, m Messages, user any) (items []item, failed []*Error) {
	if r, ok := as[Recipient](user); ok {
		for _, route := range r.routes {
			if _, ok := st.channels[route.channel]; !ok {
				failed = append(failed, complete(d, st.unknown(fmt.Sprintf("unknown channel %q", route.channel)), nil))
			}
		}
	}
	add := func(c Channel, message any) {
		d := d
		d.Channel = c.name
		if slices.ContainsFunc(items, func(i item) bool { return i.Channel == c.name }) {
			failed = append(failed, complete(d, &Error{Kind: ErrInvalid, Detail: "the notification has two messages for this channel"}, nil))
			return
		}
		to, ok, err := c.addressOf(user)
		if err == nil && !ok {
			st.logger().DebugContext(ctx, "notification: the user has no address on the channel", "channel", c.name, "notification", d.Notification, "recipient", d.Recipient)
			return
		}
		if err == nil && c.name == mailName {
			message, err = prepareMail(ctx, d, to.(mail.Address), m)
		}
		i := item{Delivery: d, channel: c, to: to, message: message}
		if err == nil {
			err = i.check(ctx)
		}
		if err != nil {
			failed = append(failed, complete(d, err, nil))
			return
		}
		items = append(items, i)
	}
	if m.Mail != nil {
		add(mailChannel, nil)
	}
	for _, message := range m.Channels {
		c, ok := st.byMessage[reflect.TypeOf(message)]
		if !ok {
			failed = append(failed, complete(d, st.unknown(fmt.Sprintf("no channel of the app sends a %T: add its Channel to notification.Config.Channels", message)), nil))
			continue
		}
		add(c, message)
	}
	return items, failed
}

func (st *state) unknown(detail string) error {
	return &Error{Kind: ErrUnknownChannel, Detail: detail + " (available: " + strings.Join(st.names(), ", ") + ")"}
}

// sendAll sends items one after another; the queue is the way to send in parallel.
func (st *state) sendAll(ctx context.Context, items []item) error {
	var failed SendError
	for _, i := range items {
		if err := st.send(ctx, i); err != nil {
			failed.Failed = append(failed.Failed, err)
		} else {
			failed.Sent = append(failed.Sent, i.Delivery)
		}
	}
	if len(failed.Failed) > 0 {
		return &failed
	}
	return nil
}

// send sends i and dispatches its event.
func (st *state) send(ctx context.Context, i item) *Error {
	var err error
	if f := st.cfg.fake; f != nil {
		err = f.Send(ctx, i.seam())
	} else if err = ctx.Err(); err == nil {
		err = i.channel.send(withDelivery(ctx, i.Delivery), i.to, i.message)
	}
	if err != nil {
		return st.fail(ctx, i.Delivery, err)
	}
	ctx = context.WithoutCancel(ctx)
	st.listen(ctx, Sent.Name(), Sent.Dispatch(ctx, i.Delivery))
	return nil
}

// fail dispatches Failed, also when it is ctx that ended.
func (st *state) fail(ctx context.Context, d Delivery, err error) *Error {
	e := complete(d, err, ErrDelivery)
	ctx = context.WithoutCancel(ctx)
	st.listen(ctx, Failed.Name(), Failed.Dispatch(ctx, Failure{d, e.Error()}))
	return e
}

func (st *state) listen(ctx context.Context, event string, err error) {
	if err != nil {
		st.logger().ErrorContext(ctx, "notification: a listener failed", "event", event, "error", err)
	}
}

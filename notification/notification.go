// Package notification sends one notification over many channels: mail, an inbox in the
// app's database, Slack, webhooks, WebSocket clients, and those of the app.
//
// A notification is a type of the app with one method, which returns its message for each
// channel:
//
//	type InvoicePaid struct{ Invoice models.Invoice }
//
//	func (n InvoicePaid) Messages(ctx context.Context, user *models.User) (notification.Messages, error) {
//		text := fmt.Sprintf("Invoice #%d is paid", n.Invoice.ID)
//		return notification.Messages{
//			Mail: mail.Message{Subject: text, Text: text},
//			Channels: []any{
//				slack.Message{Text: text},
//				inbox.Message{Type: "invoice.paid", Data: map[string]any{"invoice_id": n.Invoice.ID}},
//			},
//		}, nil
//	}
//
//	// any command
//	err := notification.Send(ctx, notifications.InvoicePaid{Invoice: inv}, &in.User)
//
// It can ask to be sent in the background, on workers of origo/queue that try each channel
// again on its own. The caller does not change, and there is no wiring:
//
//	func (InvoicePaid) ShouldQueue() bool { return true }
//
// An app without origo/queue sends it right after the database transaction, or at once.
// SendNow skips the queue for one call. The jobs table holds a queued message as plain text,
// so login codes do without ShouldQueue.
//
// # Channels
//
// Importing the package registers it as an origo module, configured by the NOTIFICATION_*
// environment variables. Mail goes through origo/mail and needs nothing more. The other
// channels are packages with a Channel, which bootstrap adds, and a Message:
//
//	origo.Section[notification.Config](cfg).Channels = []notification.Channel{
//		inbox.Channel, slack.Channel, broadcast.Channel, webhook.Channel, channels.SMS,
//	}
//
// NewChannel makes one of the app, such as channels.SMS on origo/sms.
//
// # Users
//
// A user is any type with the methods of the channels that reach it. The inbox and
// broadcast channels share NotificationKey:
//
//	func (u User) MailAddress() mail.Address { return mail.Addr(u.Email) }
//	func (u User) NotificationKey() string   { return notification.Key("user", u.ID) }
//	func (u User) SlackRoute() string        { return u.SlackWebhookURL }
//	func (u User) WebhookRoute() string      { return u.WebhookURL }
//
// One without an address on a channel is skipped there, and gets the other messages; a debug
// log says so. Route sends to an address without a user.
//
// # Transactions
//
// Send inside db.Transaction without ShouldQueue reaches the mail server or the webhook at
// once, even if the transaction then rolls back, while the inbox joins it and broadcasts wait
// for the commit. With ShouldQueue nothing leaves before the commit.
//
// # Webhooks
//
// The webhook and slack channels post over https to public addresses only, so that a URL a
// user typed can't reach the services inside your network, follow no redirect and use no
// proxy. Config.AllowPrivate lifts the first two limits, for development.
//
// Tests record what is sent and queued with origo/notification/notificationtest.
package notification

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/internal/safehttp"
	"github.com/go-origo/origo/notification/internal/seam"
)

// DefaultTimeout bounds a webhook or Slack request when Config.Timeout is zero.
const DefaultTimeout = 10 * time.Second

// Config is the notification module configuration. Override it in bootstrap with
// origo.Section[notification.Config](cfg).
type Config struct {
	// Channels are those of the app besides mail.
	Channels []Channel
	// SlackURL is the Slack incoming webhook of DefaultRoute (NOTIFICATION_SLACK_URL).
	// Errors never quote it.
	SlackURL string
	// WebhookURL is the webhook of DefaultRoute (NOTIFICATION_WEBHOOK_URL). Errors never
	// quote it.
	WebhookURL string
	// Timeout caps each webhook and Slack request (NOTIFICATION_TIMEOUT). 0 selects
	// DefaultTimeout. The mail channel has that of origo/mail.
	Timeout time.Duration
	// AllowPrivate lets the webhook and slack channels use http URLs and any address, for
	// local development (NOTIFICATION_ALLOW_PRIVATE). deploy:check warns when set.
	AllowPrivate bool
	// Queue names the queue of origo/queue where the queued messages wait
	// (NOTIFICATION_QUEUE). Empty is its default queue or, when QUEUE_QUEUES does not name
	// that one, the first of its queues by name. Set it in every process of an app whose
	// processes name different queues.
	Queue string
	// Logger gets the errors of event listeners and, at debug level, the users without an
	// address. Nil uses slog.Default().
	Logger *slog.Logger

	fake *seam.Fake
}

func init() {
	seam.Set = func(cfg any, f *seam.Fake) { cfg.(*Config).fake = f }
	seam.From = func(ctx context.Context) (seam.State, error) {
		st, err := module.From(ctx)
		if err != nil {
			return seam.State{}, err
		}
		return seam.State{
			Defaults:     map[string]string{"slack": st.cfg.SlackURL, "webhook": st.cfg.WebhookURL},
			AllowPrivate: st.cfg.AllowPrivate, Timeout: st.cfg.Timeout, Client: st.client, Faked: st.cfg.fake != nil,
		}, nil
	}
}

var module = origo.Register(origo.Module[Config, *state]{
	Name:    "notification",
	Default: Config{Timeout: DefaultTimeout},
	Env: func(c *Config, env *origo.Env) {
		c.SlackURL = env.String("SLACK_URL", c.SlackURL)
		c.WebhookURL = env.String("WEBHOOK_URL", c.WebhookURL)
		c.Timeout = env.Duration("TIMEOUT", c.Timeout)
		c.AllowPrivate = env.Bool("ALLOW_PRIVATE", c.AllowPrivate)
		c.Queue = env.String("QUEUE", c.Queue)
	},
	Validate: validate,
	Start:    start,
	Setup:    setup,
	Stop:     func(_ context.Context, st *state) error { st.client.Close(); return nil },
	Deploy:   deploy,
	Describe: func(st *state) string { return "channels " + strings.Join(st.names(), ", ") },
})

type state struct {
	cfg       Config
	client    *safehttp.Client
	channels  map[string]Channel
	byMessage map[reflect.Type]Channel
	queued    bool // the app has a queue channel, set by setup
}

func (st *state) logger() *slog.Logger {
	if st.cfg.Logger != nil {
		return st.cfg.Logger
	}
	return slog.Default()
}

func validName(name string) bool {
	return name != "" && len(name) <= 32 && name[0] >= 'a' && name[0] <= 'z' &&
		strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

func validate(c Config) error {
	var errs []error
	names, messages := map[string]bool{mailName: true}, map[reflect.Type]string{}
	for _, ch := range c.Channels {
		switch other, taken := messages[ch.message]; {
		case !validName(ch.name):
			errs = append(errs, errors.New("the name of a channel must be lower case letters, digits and _, starting with a letter, at most 32 bytes"))
			continue
		case ch.address == nil || ch.send == nil:
			errs = append(errs, fmt.Errorf("channel %q has a nil function", ch.name))
		case names[ch.name]:
			errs = append(errs, fmt.Errorf("two channels have the name %q", ch.name))
		case ch.message.Kind() == reflect.Interface:
			errs = append(errs, fmt.Errorf("channel %q: its messages must have a type of their own, not the interface %v", ch.name, ch.message))
		case taken:
			errs = append(errs, fmt.Errorf("channels %q and %q both send a %v", other, ch.name, ch.message))
		}
		names[ch.name], messages[ch.message] = true, ch.name
	}
	for _, u := range urls(c) {
		if err := seam.CheckURL(u.url, c.AllowPrivate); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", u.name, err))
		}
	}
	if c.Timeout < 0 {
		errs = append(errs, errors.New("NOTIFICATION_TIMEOUT must not be negative"))
	}
	return errors.Join(errs...)
}

type namedURL struct{ name, url string }

// urls returns the configured ones.
func urls(c Config) []namedURL {
	all := []namedURL{{"NOTIFICATION_SLACK_URL", c.SlackURL}, {"NOTIFICATION_WEBHOOK_URL", c.WebhookURL}}
	return slices.DeleteFunc(all, func(u namedURL) bool { return u.url == "" })
}

func start(c Config) (*state, error) {
	if c.Timeout == 0 {
		c.Timeout = DefaultTimeout
	}
	st := &state{
		cfg: c, client: safehttp.New(safehttp.Options{AllowPrivate: c.AllowPrivate}),
		channels: map[string]Channel{mailName: mailChannel}, byMessage: map[reflect.Type]Channel{},
	}
	for _, ch := range c.Channels {
		st.channels[ch.name], st.byMessage[ch.message] = ch, ch
	}
	return st, nil
}

func deploy(c Config) []string {
	var warns []string
	if c.AllowPrivate {
		warns = append(warns, "NOTIFICATION_ALLOW_PRIVATE is true: webhooks may travel in clear text and reach addresses inside your network")
	}
	for _, u := range urls(c) {
		switch err := seam.CheckURL(u.url, false); {
		case errors.Is(err, seam.ErrPrivate):
			warns = append(warns, u.name+" points to a non-public address")
		case err != nil:
			warns = append(warns, u.name+" is not an https URL")
		}
	}
	return warns
}

// names lists the channels of the app.
func (st *state) names() []string { return slices.Sorted(maps.Keys(st.channels)) }

// Package notifications sends one notification over many channels: mail, a table of the
// app's database, webhooks, Slack, WebSocket clients, the log, and those of the app.
//
// A notification names its channels and has one method for each:
//
//	type InvoicePaid struct{ Invoice models.Invoice }
//
//	func (InvoicePaid) Type() string { return "invoice.paid" }
//
//	func (InvoicePaid) Via(context.Context, any) []string {
//		return []string{notifications.ChannelMail, notifications.ChannelDatabase}
//	}
//
//	func (n InvoicePaid) ToMail(context.Context, any) (mail.Mailable, error) {
//		return mail.Message{Subject: "Invoice paid", Text: "Thank you!"}, nil
//	}
//
//	func (n InvoicePaid) ToDatabase(context.Context, any) (any, error) {
//		return map[string]any{"invoice_id": n.Invoice.ID}, nil
//	}
//
//	// any command
//	err := notifications.Send(ctx, user, InvoicePaid{invoice})
//
// Importing the package registers it as an origo module, configured by the
// NOTIFICATIONS_* environment variables.
//
// # Recipients
//
// A recipient is any value that says where a channel reaches it. The mail channel takes a
// mail.Addresser, so a user model with a MailAddress method needs nothing more. The
// database and broadcast channels need a key, from Notifiable:
//
//	func (u User) NotificationKey() string { return notifications.Key("user", u.ID) }
//
// The other channels ask Router, which can also replace the address of these three:
//
//	func (u User) NotificationRoute(channel string) any {
//		if channel == notifications.ChannelSlack {
//			return u.SlackWebhookURL
//		}
//		return nil
//	}
//
// Route sends to an address without a model, over the channels it names and whatever Via
// says:
//
//	err := notifications.Route("mail", "ops@example.com").Route("slack", url).Send(ctx, n)
//
// A channel without a route for its recipient fails with ErrNoRoute, never silently: let
// Via leave it out for those who don't use it.
//
// # Failures
//
// Send first builds the message of every recipient and channel, and sends none if one
// can't be built: an unknown channel, a missing route or an invalid message. Then it
// sends them one after another. One that fails does not stop the others, and the
// *SendError lists both. Calling Send again would repeat those that arrived: queue them
// instead, so that each is retried on its own.
//
// # Queues
//
// Queued returns one payload for each recipient and channel, and Deliver is the command
// that sends one. With origo/queue, bind it to a job:
//
//	var Notify = queue.Job[notifications.Queued]("notifications.send")
//
//	// routes.Register
//	a.Queue("notifications.send").Command(notifications.Deliver)
//
//	// any command, also inside db.Transaction
//	jobs, err := notifications.To(user).Queued(ctx, InvoicePaid{invoice})
//	if err != nil {
//		return err
//	}
//	return Notify.DispatchMany(ctx, jobs)
//
// Inside db.Transaction the jobs join it: a rollback drops them all, and no worker sends
// one before the commit. Send there reaches the mail server or the webhook at once,
// even if the transaction then rolls back, while the database channel joins it and
// broadcasts wait for the commit. A command that is not in a transaction gets all of its
// jobs or none, since DispatchMany inserts them together.
//
// The queue stores each message whole, with the address it goes to: a Slack webhook URL
// or a password reset link is in the database until the job is deleted. DefaultRoute
// keeps the URL of the configuration out of it. A job can run twice: the database channel
// then stores the notification once, a webhook and Resend get the same Idempotency-Key, and
// an email of another provider or a Slack message can arrive twice.
//
// # Database
//
// A migration creates the table of the database channel:
//
//	migrate.Migration{Name: "2026_01_02_150405_create_notifications_table", Run: notifications.CreateNotificationsTable}
//
// For(user) lists, counts, marks and deletes the notifications of one recipient, and
// Prune the old ones of all. They use the default connection of origo/database and
// join the transaction of ctx.
//
// # Broadcast
//
// The broadcast channel dispatches the event Broadcast, keyed by the recipient, on the
// broker of the app. A subscription lets clients follow their own:
//
//	a.WS("notifications").Subscribe(notifications.Broadcast, func(_ context.Context, in struct {
//		User models.User `ext:"auth"`
//	}) (string, core.NoErrors) {
//		return in.User.NotificationKey(), nil
//	})
//
// Nothing is kept for a client that is not connected, so add the database channel: both
// carry the same ID.
//
// # Webhooks
//
// The webhook and slack channels post JSON over https to public addresses only, so that a
// URL a user typed can't reach the services inside your network, and follow no redirect.
// Config.AllowInsecureURLs lifts both limits, for development and for hooks inside a
// trusted network.
//
// # Other channels
//
// Config.Channels adds channels, such as SMS, or replaces those above by name. See
// Channel and QueueableChannel.
//
// Tests record what is sent with origo/notifications/notificationtest.
package notifications

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/notifications/internal/seam"
)

// The built-in channels, for Via and Route.
const (
	ChannelMail      = "mail"
	ChannelDatabase  = "database"
	ChannelBroadcast = "broadcast"
	ChannelWebhook   = "webhook"
	ChannelSlack     = "slack"
	ChannelLog       = "log"
)

// DefaultTimeout bounds a webhook or Slack request when Config.Timeout is zero.
const DefaultTimeout = 10 * time.Second

// Config is the notifications module configuration. Override it in bootstrap with
// origo.Section[notifications.Config](cfg).
type Config struct {
	// Channels adds channels by name, or replaces a built-in one. A name has lower case
	// letters, digits and _, starts with a letter and is at most 32 bytes. Whoever sets a
	// channel closes it.
	Channels map[string]Channel
	// SlackURL is the Slack incoming webhook of DefaultRoute (NOTIFICATIONS_SLACK_URL).
	// Errors never quote it.
	SlackURL string
	// WebhookURL is the webhook of DefaultRoute (NOTIFICATIONS_WEBHOOK_URL). Errors never
	// quote it.
	WebhookURL string
	// Timeout caps each webhook and Slack request (NOTIFICATIONS_TIMEOUT). 0 selects
	// DefaultTimeout. The mail channel has that of origo/mail.
	Timeout time.Duration
	// AllowInsecureURLs lets the webhook and slack channels use http:// URLs, honor
	// HTTP_PROXY/HTTPS_PROXY, and reach loopback, private and link-local addresses
	// (NOTIFICATIONS_ALLOW_INSECURE_URLS). deploy:check warns when set.
	AllowInsecureURLs bool
	// Logger is used by the log channel and for the errors of event listeners. Nil uses
	// slog.Default().
	Logger *slog.Logger

	fake *seam.Fake
}

func init() { seam.Set = func(cfg any, f *seam.Fake) { cfg.(*Config).fake = f } }

var module = origo.Register(origo.Module[Config, *state]{
	Name:    "notifications",
	Default: Config{Timeout: DefaultTimeout},
	Env: func(c *Config, env *origo.Env) {
		c.SlackURL = env.String("SLACK_URL", c.SlackURL)
		c.WebhookURL = env.String("WEBHOOK_URL", c.WebhookURL)
		c.Timeout = env.Duration("TIMEOUT", c.Timeout)
		c.AllowInsecureURLs = env.Bool("ALLOW_INSECURE_URLS", c.AllowInsecureURLs)
	},
	Validate: validate,
	Start:    start,
	Stop: func(_ context.Context, st *state) error {
		st.client.CloseIdleConnections()
		return nil
	},
	Deploy:   deploy,
	Describe: describe,
})

type state struct {
	cfg    Config
	client *http.Client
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
	for _, name := range slices.Sorted(maps.Keys(c.Channels)) {
		if !validName(name) {
			errs = append(errs, errors.New("a name in Channels must be lower case letters, digits and _, starting with a letter, at most 32 bytes"))
		} else if isNil(c.Channels[name]) {
			errs = append(errs, fmt.Errorf("channel %q is nil", name))
		}
	}
	for _, u := range []struct{ name, url string }{
		{"NOTIFICATIONS_SLACK_URL", c.SlackURL}, {"NOTIFICATIONS_WEBHOOK_URL", c.WebhookURL},
	} {
		if u.url == "" {
			continue
		}
		if err := checkURL(u.url, c.AllowInsecureURLs); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", u.name, err))
		}
	}
	if c.Timeout < 0 {
		errs = append(errs, errors.New("NOTIFICATIONS_TIMEOUT must not be negative"))
	}
	return errors.Join(errs...)
}

func start(c Config) (*state, error) {
	if c.Timeout == 0 {
		c.Timeout = DefaultTimeout
	}
	c.Channels = maps.Clone(c.Channels)
	return &state{cfg: c, client: newClient(c.AllowInsecureURLs)}, nil
}

func deploy(c Config) []string {
	var warns []string
	if c.AllowInsecureURLs {
		warns = append(warns, "NOTIFICATIONS_ALLOW_INSECURE_URLS is set: webhooks may travel in clear text and reach addresses inside your network")
	}
	for _, u := range []struct{ name, url string }{
		{"NOTIFICATIONS_SLACK_URL", c.SlackURL}, {"NOTIFICATIONS_WEBHOOK_URL", c.WebhookURL},
	} {
		if u.url == "" {
			continue
		}
		if err := checkURL(u.url, false); err != nil {
			if errors.Is(err, errPrivateAddress) {
				warns = append(warns, u.name+" points to a non-public address")
			} else {
				warns = append(warns, u.name+" is not an https URL")
			}
		}
	}
	return warns
}

func describe(st *state) string {
	return "channels " + strings.Join(st.names(), ", ")
}

// names lists the channels of the app.
func (st *state) names() []string {
	names := slices.AppendSeq(slices.Collect(maps.Keys(builtins)), maps.Keys(st.cfg.Channels))
	slices.Sort(names)
	return slices.Compact(names)
}

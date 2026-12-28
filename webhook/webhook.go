// Package webhook sends the events of an app to the servers of its customers: signed,
// retried for three days, and never into your own network.
//
// The messages follow the Standard Webhooks specification
// (https://www.standardwebhooks.com), so customers verify them with the library of their
// language, or in Go with Verify. An event has a name and typed data:
//
//	// package orders
//	var Paid = webhook.Event[PaidData]("order.paid")
//
//	err := db.Transaction(ctx, func(ctx context.Context) error {
//		if err := model.Save(ctx, &order); err != nil {
//			return err
//		}
//		return Paid.Send(ctx, order.AccountID, PaidData{OrderID: order.ID})
//	})
//
// Send joins the transaction, so nothing is sent for data that is rolled back, and nothing
// is lost after the commit. It stores one delivery for each endpoint that the owner added
// for the event:
//
//	type AddInput struct {
//		webhook.NewEndpoint             // url and events
//		User                models.User `ext:"auth"`
//	}
//
//	type AddOutput struct {
//		webhook.Endpoint
//		Secret string `json:"secret"`
//	}
//
//	func Add(ctx context.Context, in AddInput) (AddOutput, core.Err[webhook.Refused]) {
//		ep, secret, err := webhook.CreateEndpoint(ctx, in.User.AccountID, in.NewEndpoint)
//		return AddOutput{ep, secret}, err
//	}
//
// The command declares webhook.Refused, whose reason says what is wrong with the URL: without
// it the customer gets an internal error. In the same way DeleteEndpoint, RotateSecret and
// Deliveries need webhook.NotFound, and UpdateEndpoint and Redeliver need both, as in
// core.Err2[webhook.NotFound, webhook.Refused].
//
// The owner is any text that names your customer, such as "team:42". Take it from the user
// who is logged in, never from the input: each function refuses the endpoints and
// deliveries of another owner with NotFound. Show the customer the secret then, since no
// function returns it again.
//
// An owner may have 10 endpoints, or WEBHOOK_MAX_ENDPOINTS: each of them gets the message, so
// without a maximum a customer could make the app flood the server of someone else.
//
// This package doesn't know which events the app sends: an endpoint for a misspelled one,
// such as "order.payd", is saved and never gets anything. Check the names in the commands
// that create and update endpoints:
//
//	for _, name := range in.Events {
//		if !slices.Contains(eventNames, name) {
//			return AddOutput{}, webhook.Refused{Reason: "there is no event " + name}
//		}
//	}
//
// # Setup
//
// The app needs origo/database, origo/queue, a migration and HASH_KEY, 32 random bytes in
// base64 (openssl rand -base64 32), which encrypts the secrets. It does not start without
// the queue channel or the key:
//
//	Channels: []core.Channel{queue.New()}
//
//	migrate.Migration{Name: "2026_01_02_150405_create_webhook_tables", Run: webhook.CreateTables}
//
// This package binds its job, "webhook.deliver", and the command webhook:prune. Locally,
// WEBHOOK_ALLOW_PRIVATE=true sends to http://localhost too. In production, give the job a
// queue of its own, so that customers whose servers hang don't hold up your other jobs
// (deploy:check warns without one):
//
//	QUEUE_QUEUES=default=5,webhooks=20
//	WEBHOOK_QUEUE=webhooks
//
// # Deliveries
//
// A delivery is done when the endpoint answers with a 2xx status within WEBHOOK_TIMEOUT. It
// is otherwise tried 10 times in about 75 hours, each time with the same webhook-id and the
// same bytes: after 5 seconds, 5 and 30 minutes, then 2, 5, 10, 14, 20 and 24 hours, with up
// to a tenth more at random, and never before the Retry-After of the answer, up to a day.
// Redirects are not followed. An endpoint can get a message twice, when a worker dies or the
// database fails after sending it, and in another order than they were sent.
//
// An endpoint that answers 410 is disabled. So is one where a delivery is given up while
// nothing has succeeded for 5 days. EndpointDisabled then tells your app, and
// UpdateEndpoint enables it again:
//
//	a.On(webhook.EndpointDisabled).Command(hooks.TellOwner)
//
// Deliveries is the log to show the customer, with the status and the start of the last
// answer, and Redeliver sends one again. Each message is stored as plain text, with what it
// says of a person, until Prune deletes it: run webhook:prune from a daily cron job.
//
// # Addresses
//
// An endpoint must have an https URL whose host has only public addresses, checked when it
// is saved and again on each connection, so that a customer can't reach a service of your
// network, whatever a name resolves to. HTTP_PROXY and HTTPS_PROXY are ignored.
//
// Tests record the events with package webhooktest, without a database or a network.
package webhook

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/hash"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/job"
	"github.com/go-origo/origo/internal/safehttp"
	"github.com/go-origo/origo/webhook/internal/seam"
)

// Config configures the webhook module, from WEBHOOK_* variables and
// origo.Section[webhook.Config].
type Config struct {
	// AllowPrivate allows endpoints with http URLs and on any address, for local
	// development (WEBHOOK_ALLOW_PRIVATE). In production it opens the network of the app to
	// its customers: deploy:check warns.
	AllowPrivate bool
	// Timeout is how long an endpoint may take to answer, 15 seconds by default and at most
	// 30 (WEBHOOK_TIMEOUT).
	Timeout time.Duration
	// Queue names the queue of origo/queue where deliveries wait (WEBHOOK_QUEUE), which
	// QUEUE_QUEUES must name too. Empty is its default queue or, when QUEUE_QUEUES does not
	// name that one, the first of its queues by name. Set it in every process of the app.
	Queue string
	// MaxEndpoints is how many endpoints an owner may have, 10 by default and at least 1
	// (WEBHOOK_MAX_ENDPOINTS). Each of them may get every message.
	MaxEndpoints int

	fake *seam.Fake
}

const (
	maxTimeout = 30 * time.Second
	// defaultQueue is queue.DefaultQueue, which this package does not import.
	defaultQueue = "default"
)

func init() { seam.Set = func(cfg any, f *seam.Fake) { cfg.(*Config).fake = f } }

var module = origo.Register(origo.Module[Config, *state]{
	Name:    "webhook",
	Default: Config{Timeout: 15 * time.Second, MaxEndpoints: 10},
	Env: func(c *Config, env *origo.Env) {
		c.AllowPrivate = env.Bool("ALLOW_PRIVATE", c.AllowPrivate)
		c.Timeout = env.Duration("TIMEOUT", c.Timeout)
		c.Queue = env.String("QUEUE", c.Queue)
		c.MaxEndpoints = env.Int("MAX_ENDPOINTS", c.MaxEndpoints)
	},
	Validate: func(c Config) error {
		if c.Timeout <= 0 || c.Timeout > maxTimeout {
			return fmt.Errorf("WEBHOOK_TIMEOUT must be positive and at most %v", maxTimeout)
		}
		if c.MaxEndpoints < 1 {
			return errors.New("WEBHOOK_MAX_ENDPOINTS must be at least 1")
		}
		return nil
	},
	Start: start,
	Setup: setup,
	Stop:  func(_ context.Context, st *state) error { st.client.Close(); return nil },
	Deploy: func(c Config) []string {
		var warnings []string
		if c.AllowPrivate {
			warnings = append(warnings, "WEBHOOK_ALLOW_PRIVATE is true: customers can make the app send requests inside its own network")
		}
		if c.Queue == "" || c.Queue == defaultQueue {
			warnings = append(warnings, "WEBHOOK_QUEUE names no queue of its own: customers whose servers are slow hold up the other jobs of the app; name one, such as webhooks, and add it to QUEUE_QUEUES")
		}
		return warnings
	},
	Describe: func(st *state) string {
		if st.cfg.AllowPrivate {
			return "private addresses allowed"
		}
		return "public addresses only"
	},
})

type state struct {
	cfg    Config
	client *safehttp.Client
}

func start(c Config) (*state, error) {
	o := safehttp.Options{AllowPrivate: c.AllowPrivate}
	if c.fake != nil {
		o.Lookup = c.fake.Lookup
	}
	return &state{cfg: c, client: safehttp.New(o)}, nil
}

func setup(app *core.App, st *state) error {
	if app.HasChannel(channel.Key{}, "cli") {
		app.CLI("webhook:prune").
			Doc(core.Doc{Summary: "Delete old webhook messages and their deliveries"}).
			Command(prune)
	}
	if st.cfg.fake != nil {
		return nil
	}
	var errs []error
	chain, err := job.Bind(app, deliverJob, jobOptions(st.cfg.Queue))
	switch {
	case err != nil:
		errs = append(errs, err)
	case chain == nil:
		errs = append(errs, errors.New("deliveries need origo/queue: add queue.New() to origo.Config.Channels"))
	default:
		chain.Doc(core.Doc{Summary: "Send a webhook to an endpoint"}).Command(st.deliver)
	}
	if _, err := hash.Encrypt(app.AppContext(channel.Key{}, context.Background()), nil); err != nil {
		errs = append(errs, fmt.Errorf("the secrets of endpoints are stored encrypted, with 32 random bytes in base64 (openssl rand -base64 32): %w", err))
	}
	return errors.Join(errs...)
}

type (
	// NotFound is the failure for an endpoint or a delivery that does not exist or belongs
	// to another owner.
	NotFound struct {
		core.NotFound[NotFound] `code:"webhook_not_found" message:"no such webhook endpoint or delivery"`
	}
	// Refused is the failure for an endpoint that can't be saved, such as one more than
	// Config.MaxEndpoints, or a delivery that can't be sent again. Reason is text for the customer.
	Refused struct {
		core.Invalid[Refused] `code:"webhook_refused" message:"the webhook endpoint was refused"`
		Reason                string `json:"reason"`
	}
)

// Error returns the reason, which clients see.
func (r Refused) Error() string { return r.Reason }

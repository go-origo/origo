// Package billing sells subscriptions and one-time payments through a payment provider: a
// hosted checkout, the provider's portal, invoices, and a copy of the subscriptions in the
// app's database that signed webhooks keep up to date. The names and the behaviour follow
// Laravel Cashier; Laravel for Go has no billing package.
//
// The app embeds Billing with its user model, which says who pays:
//
//	type App struct {
//		core.Core[App]
//		auth.Auth[App, models.User]
//		billing.Billing[App, models.User]
//	}
//
//	func (u User) BillingCustomer() billing.Customer {
//		return billing.Customer{ID: u.AuthIdentifier(), Email: u.Email, Name: u.Name}
//	}
//
// CreateTables is its migration, and one route receives the webhooks:
//
//	{Name: "2026_12_28_100000_create_billing_tables", Run: billing.CreateTables},
//
//	a.Public().HTTP("POST /billing/webhook").Handler(billing.Webhook())
//
// Commands reach the customer with For. The frontend sends the browser to the URL of the
// checkout:
//
//	checkout, err := billing.For(user).NewSubscription("pro").Checkout(ctx)
//
// A command behind WithSubscription, or that takes the subscription as an input, answers 402
// to a user without one, on every channel:
//
//	Subscription billing.Subscription  `ext:"billing"` // required
//	Subscription *billing.Subscription `ext:"billing"` // nil without one
//
// # Trials
//
// TrialDays gives a trial to every subscription it sells, as Laravel Cashier does, also to a
// customer who had one before: whoever cancels and subscribes again never pays. Give it only to
// customers without an earlier subscription:
//
//	sale := billing.For(user).NewSubscription("pro")
//	earlier, err := billing.For(user).Subscription(ctx)
//	if err != nil {
//		return SubscribeOutput{}, err
//	}
//	if earlier == nil {
//		sale = sale.TrialDays(14)
//	}
//	checkout, err := sale.Checkout(ctx)
//
// # Without an account
//
// BILLING_DRIVER is fake by default: the checkout and the portal are pages of the app, under
// /billing/fake/, with buttons to pay and to decline. Nobody pays there, so the app starts
// with it only when APP_ENV is local or testing. Commands on the CLI, in a worker or on MCP
// over stdio can open a checkout too: it is paid on the pages of the HTTP server, which must
// run at BILLING_URL. The fake keeps its state in memory and goes on from the app's tables
// after a restart or a change by another process; only its invoices are gone then.
//
// A real provider, such as that of the package billing/stripe, is imported in the
// bootstrap, and the environment selects it:
//
//	import _ "github.com/go-origo/origo/billing/stripe"
//
//	BILLING_DRIVER=stripe
//	BILLING_URL=stripe://sk_live_...
//	BILLING_WEBHOOK_SECRET=whsec_...
//	BILLING_RETURN_URL=https://app.example.com/billing
//	BILLING_PRICES=pro=price_1,team=price_2
//
// # Events
//
// CheckoutCompleted tells the app to deliver what was bought. Put its listener on a queue: the
// job joins the transaction that records the checkout, while a listener of ON runs after
// the commit and is not repeated when it fails:
//
//	a.QUEUE("orders.fulfil", queue.When(billing.CheckoutCompleted)).Command(orders.Fulfil)
//
// Changing the provider does not move the customers: their subscriptions stay at the old one.
package billing

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/drivers"
)

// Fake is the driver for development: see the package documentation.
const Fake = "fake"

// Config is the configuration of the module. Change it in the bootstrap with
// origo.Section[billing.Config](cfg).
type Config struct {
	// Driver is Fake, the default, or the name of one of Drivers (BILLING_DRIVER).
	Driver string
	// Drivers are the drivers Driver may name besides Fake.
	// Importing the package of one adds it. Append one of the app's own, which
	// replaces an imported one with its name.
	Drivers []Driver
	// URL is the address and key of the provider (BILLING_URL). For Fake it is the address
	// of the app, http://localhost:8080 by default.
	URL string
	// WebhookSecret verifies the webhooks (BILLING_WEBHOOK_SECRET). Every driver but Fake
	// needs it.
	WebhookSecret string
	// ReturnURL is the page of the frontend after a checkout, with ?checkout=success or
	// ?checkout=canceled, and after the portal (BILLING_RETURN_URL). Every driver but Fake
	// needs it.
	ReturnURL string
	// Prices gives the prices of the provider names for the app, as name=price
	// (BILLING_PRICES, comma-separated). Of a repeated name the first price is sold, and the
	// others still count for those who have them. Without any, Fake takes every name.
	Prices []string
	// KeepPastDue keeps the access while the provider tries a failed renewal again
	// (BILLING_KEEP_PAST_DUE).
	KeepPastDue bool

	env string // AppConfig.Env
}

type state struct {
	cfg      Config
	provider Provider
	prices   []price
	// webhook is the address of the route of Webhook. Billing sets it during the build.
	webhook string
}

var module = origo.Register(origo.Module[Config, *state]{
	Name:    "billing",
	Default: Config{Driver: Fake},
	Env: func(c *Config, env *origo.Env) {
		c.Driver = env.String("DRIVER", c.Driver)
		c.URL = env.String("URL", c.URL)
		c.WebhookSecret = env.String("WEBHOOK_SECRET", c.WebhookSecret)
		c.ReturnURL = env.String("RETURN_URL", c.ReturnURL)
		if prices := env.List("PRICES"); prices != nil {
			c.Prices = prices
		}
		c.KeepPastDue = env.Bool("KEEP_PAST_DUE", c.KeepPastDue)
	},
	Defaults: func(c *Config, app origo.AppConfig) { c.env = app.Env },
	Validate: validate,
	Start:    start,
	Middleware: func(st *state) func(http.Handler) http.Handler {
		if f, ok := st.provider.(*fake); ok {
			return f.middleware
		}
		return nil
	},
	Deploy: func(c Config) []string {
		if d, err := c.driver(); err == nil && d.Deploy != nil {
			return d.Deploy(c.URL, c.env)
		}
		return nil
	},
	Describe: func(st *state) string { return st.cfg.Driver },
})

// driver returns the driver c selects. One of Drivers may replace the fake, as billingtest
// does.
func (c *Config) driver() (Driver, error) {
	names := Fake
	for _, d := range c.Drivers {
		if d.Name == c.Driver && d.Open != nil {
			return d, nil
		}
		names += ", " + d.Name
	}
	if c.Driver != Fake {
		return Driver{}, fmt.Errorf("BILLING_DRIVER is unknown: use one of %s, or %s", names, drivers.Import("billing", c.Driver, "stripe"))
	}
	if c.env != "local" && c.env != "testing" {
		return Driver{}, errors.New("BILLING_DRIVER is fake, where nobody pays: it needs APP_ENV=local or APP_ENV=testing; elsewhere select a real driver")
	}
	return Driver{
		Name: Fake,
		Open: func(url, _ string) (Provider, error) { return newFake(url), nil },
		Validate: func(url, _ string) error {
			if err := checkURL(url); err != nil {
				return fmt.Errorf("BILLING_URL: %w", err)
			}
			return nil
		},
	}, nil
}

func validate(c Config) error {
	d, err := c.driver()
	if err != nil {
		return err
	}
	var errs []error
	if d.Validate != nil && (d.Name != Fake || c.URL != "") {
		if err := d.Validate(c.URL, c.WebhookSecret); err != nil {
			errs = append(errs, err)
		}
	}
	if d.Name != Fake && c.WebhookSecret == "" {
		errs = append(errs, errors.New("BILLING_WEBHOOK_SECRET is required: without it anybody could send webhooks"))
	}
	if c.ReturnURL != "" {
		if err := checkURL(c.ReturnURL); err != nil {
			errs = append(errs, fmt.Errorf("BILLING_RETURN_URL: %w", err))
		}
	} else if d.Name != Fake {
		errs = append(errs, errors.New("BILLING_RETURN_URL is required: the page of the frontend after a checkout"))
	}
	_, err = parsePrices(c.Prices)
	return errors.Join(append(errs, err)...)
}

func start(c Config) (*state, error) {
	d, err := c.driver()
	if err != nil {
		return nil, err
	}
	st := &state{cfg: c}
	if st.prices, err = parsePrices(c.Prices); err != nil {
		return nil, err
	}
	if st.provider, err = d.Open(c.URL, c.WebhookSecret); err != nil {
		return nil, err
	}
	return st, nil
}

// checkURL refuses what is not the absolute address of a web page.
func checkURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return errors.New("must be an absolute http or https URL")
	}
	return nil
}

// price is one entry of BILLING_PRICES.
type price struct{ name, id string }

func parsePrices(list []string) ([]price, error) {
	prices := make([]price, 0, len(list))
	for _, entry := range list {
		name, id, ok := strings.Cut(entry, "=")
		p := price{strings.TrimSpace(name), strings.TrimSpace(id)}
		if !ok || p.name == "" || p.id == "" {
			return nil, errors.New("BILLING_PRICES must be a list such as pro=price_1,team=price_2")
		}
		if slices.ContainsFunc(prices, func(o price) bool { return o.id == p.id }) {
			return nil, errors.New("BILLING_PRICES lists a price twice: each has one name")
		}
		prices = append(prices, p)
	}
	return prices, nil
}

// priceID returns the price sold as name.
func (st *state) priceID(name string) (string, error) {
	for _, p := range st.prices {
		if p.name == name {
			return p.id, nil
		}
	}
	if st.cfg.Driver == Fake && len(st.prices) == 0 && name != "" {
		return name, nil
	}
	return "", fmt.Errorf("billing: BILLING_PRICES has no price named %q", name)
}

func (st *state) priceName(id string) string {
	for _, p := range st.prices {
		if p.id == id {
			return p.name
		}
	}
	return id
}

// Billable is implemented by the model that pays: the user or, for a subscription that
// several users share, their team. When models of two types pay, see Customer.ID.
type Billable interface{ BillingCustomer() Customer }

// Billing is the extension an App embeds, once, with its user model U. Something in the app
// must give the user as ext:"auth", as origo/auth does.
type Billing[S any, U Billable] struct{ core.Ext[S] }

type user[U any] struct {
	User U `ext:"auth"`
}

type maybeSubscribed struct {
	Subscription *Subscription `ext:"billing"`
}

type pricesKey struct{}

// WithSubscription lets only users with a subscription through, to one of prices if there
// are any; the others get SubscriptionRequired, and guests what ext:"auth" gives them.
func (b *Billing[S, U]) WithSubscription(prices ...string) *S {
	return b.Chain(func(chain *core.App) {
		//origo:ignore unclosed -- the user closes the chain
		chain.Set(pricesKey{}, prices).With(func(ctx context.Context, in user[U], next core.Next) core.Err[SubscriptionRequired] {
			if ok, err := For(in.User).Subscribed(ctx, prices...); err != nil {
				return err
			} else if !ok {
				return SubscriptionRequired{}
			}
			err := next(ctx)
			return err
		})
	})
}

// Setup implements the core extension hook.
func (b *Billing[S, U]) Setup(app *core.App) error {
	st, err := module.Of(app)
	if err != nil {
		return err
	}
	app.Resolver("billing", func(ctx context.Context, in user[U]) (*Subscription, core.NoErrors) {
		subs, err := For(in.User).Subscriptions(ctx)
		if i := slices.IndexFunc(subs, Subscription.valid); i >= 0 {
			return &subs[i], err
		}
		return nil, err
	})
	app.Resolver("billing", func(_ context.Context, in maybeSubscribed) (Subscription, core.Err[SubscriptionRequired]) {
		if in.Subscription == nil {
			return Subscription{}, SubscriptionRequired{}
		}
		return *in.Subscription, nil
	})
	app.OnBuild(func(cmd *core.Info) error {
		if _, ok := cmd.RawHTTPHandler(channel.Key{}).(webhook); ok {
			st.webhook = cmd.Address("http")
		}
		prices, _ := cmd.Value(pricesKey{})
		names, _ := prices.([]string)
		for _, name := range names {
			if _, err := st.priceID(name); err != nil {
				return err
			}
		}
		return nil
	})
	if f, ok := st.provider.(*fake); ok {
		f.attach(app, st)
	}
	return nil
}

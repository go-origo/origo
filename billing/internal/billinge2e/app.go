// Package billinge2e is a test-only module, never released: an app that sells subscriptions, and
// the tests of origo/billing against it on SQLite and, with ORIGO_TEST_POSTGRES_DSN, on
// PostgreSQL. It builds only in the workspace of .github/scripts/test-workspace.sh.
package billinge2e

import (
	"context"
	"strconv"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/billing"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/postgres"
	"github.com/go-origo/origo/database/sqlite"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

// App is the app.
type App struct {
	core.Core[App]
	auth.Auth[App, User]
	billing.Billing[App, User]
	Migrations
}

// Migrations is an alias so that the embedded field does not hide Core.Commands.
type Migrations = migrate.Commands[App]

// User is who logs in and who pays.
type User struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

// AuthIdentifier implements auth.Authenticatable.
func (u User) AuthIdentifier() string { return strconv.FormatInt(u.ID, 10) }

// AuthPassword implements auth.Authenticatable.
func (User) AuthPassword() string { return "" }

// AuthRememberToken implements auth.Authenticatable.
func (User) AuthRememberToken() string { return "" }

// BillingCustomer implements billing.Billable.
func (u User) BillingCustomer() billing.Customer {
	return billing.Customer{ID: u.AuthIdentifier(), Email: u.Email, Name: u.Name}
}

// Options returns the whole app for origo.Run.
func Options() origo.Options[App] {
	return origo.Options[App]{
		App: App{Migrations: migrate.New[App](migrate.Options{Migrations: []migrate.Migration{
			{Name: "2026_12_28_100000_create_billing_tables", Run: billing.CreateTables},
		}})},
		Config: origo.Config{
			Name:     "reports",
			Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{Path: "/mcp"}), ws.New(ws.Config{})},
		},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[db.Config](cfg).Drivers = []db.Driver{sqlite.Driver, postgres.Driver}
		},
		Routes: Routes,
	}
}

// Routes registers every command.
func Routes(a *App) {
	a.WithAuth().HTTP("POST /subscribe").Command(Subscribe)
	a.HTTP("POST /orders").Command(Order)
	a.WithSubscription("pro").HTTP("GET /reports").CLI("reports").MCP("reports").WS("reports").Command(Reports)
	a.HTTP("GET /plan").Command(Plan)
	a.HTTP("GET /offer").Command(Offer)
	a.Public().HTTP("POST /billing/webhook").Handler(billing.Webhook())
	a.CLI("billing:prune").Command(billing.Prune)
}

// SubscribeInput is the input of Subscribe.
type SubscribeInput struct {
	User *User `ext:"auth"`
}

// SubscribeOutput is the output of Subscribe.
type SubscribeOutput struct {
	URL string `json:"url"`
}

// Subscribe opens the checkout of a subscription; the frontend sends the browser to its URL. The
// trial is for customers who never had one.
func Subscribe(ctx context.Context, in SubscribeInput) (SubscribeOutput, core.NoErrors) {
	sale := billing.For(in.User).NewSubscription("pro")
	earlier, err := billing.For(in.User).Subscription(ctx)
	if err != nil {
		return SubscribeOutput{}, err
	}
	if earlier == nil {
		sale = sale.TrialDays(14)
	}
	checkout, err := sale.Checkout(ctx)
	if err != nil {
		return SubscribeOutput{}, err
	}
	return SubscribeOutput{URL: checkout.URL}, nil
}

// OrderInput is the input of Order.
type OrderInput struct {
	User     User   `ext:"auth"`
	OrderID  string `json:"order_id" validate:"required"`
	Quantity int    `json:"quantity" validate:"min=1"`
}

// Order sells credits once.
func Order(ctx context.Context, in OrderInput) (billing.Checkout, core.NoErrors) {
	checkout, err := billing.For(in.User).NewPayment("credits").Quantity(in.Quantity).Reference(in.OrderID).Checkout(ctx)
	return checkout, err
}

// Reports is for subscribers.
func Reports(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

// PlanInput is the input of Plan.
type PlanInput struct {
	Subscription billing.Subscription `ext:"billing"`
}

// PlanOutput is the output of Plan.
type PlanOutput struct {
	billing.Subscription
	Trial bool `json:"trial"`
	Pro   bool `json:"pro"`
}

// Plan shows the subscription of a subscriber.
func Plan(_ context.Context, in PlanInput) (PlanOutput, core.NoErrors) {
	return PlanOutput{in.Subscription, in.Subscription.OnTrial(), in.Subscription.HasPrice("pro")}, nil
}

// OfferInput is the input of Offer.
type OfferInput struct {
	Subscription *billing.Subscription `ext:"billing"`
}

// OfferOutput is the output of Offer.
type OfferOutput struct {
	Discount bool `json:"discount"`
}

// Offer has a discount for users without a subscription.
func Offer(_ context.Context, in OfferInput) (OfferOutput, core.NoErrors) {
	return OfferOutput{Discount: in.Subscription == nil}, nil
}

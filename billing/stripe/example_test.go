package stripe_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/billing"
	"github.com/go-origo/origo/billing/stripe"
	"github.com/go-origo/origo/core"
)

type User struct{ ID, Name, Email string }

func (u User) BillingCustomer() billing.Customer {
	return billing.Customer{ID: u.ID, Name: u.Name, Email: u.Email}
}

// The bootstrap of an app: BILLING_DRIVER=stripe selects the driver in production, while the fake
// stays the provider in development.
func Example() {
	options := origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{
			"BILLING_DRIVER":         "stripe",
			"BILLING_URL":            "stripe://sk_live_123",
			"BILLING_WEBHOOK_SECRET": "whsec_123",
			"BILLING_RETURN_URL":     "https://app.example.com/billing",
			"BILLING_PRICES":         "pro=price_1Pro,team=price_1Team",
		}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[billing.Config](cfg).Drivers = []billing.Driver{stripe.Driver}
		},
	}
	_, err := origo.New(options)
	fmt.Println(err)
	// Output: <nil>
}

type SubscribeInput struct {
	User User `ext:"auth"`
}

// A Stripe setting that origo/billing does not know.
func ExampleParam() {
	_ = func(ctx context.Context, in SubscribeInput) (billing.Checkout, core.NoErrors) {
		checkout, err := billing.For(in.User).NewSubscription("pro").
			With(stripe.Param("allow_promotion_codes", "true")).
			Checkout(ctx)
		return checkout, err
	}
}

// An event of Stripe that origo/billing does not model reaches the listeners of
// billing.WebhookReceived, such as a.ON(billing.WebhookReceived).QUEUE("billing.webhook").
func Example_webhookReceived() {
	_ = func(ctx context.Context, in billing.WebhookEvent) (core.NoOutput, core.NoErrors) {
		if in.Type != "charge.dispute.created" {
			return core.NoOutput{}, nil
		}
		var dispute struct {
			Data struct {
				Object struct {
					ID string `json:"id"`
				} `json:"object"`
			} `json:"data"`
		}
		if err := json.Unmarshal(in.Payload, &dispute); err != nil {
			return core.NoOutput{}, err
		}
		slog.WarnContext(ctx, "a payment is disputed", "dispute", dispute.Data.Object.ID)
		return core.NoOutput{}, nil
	}
}

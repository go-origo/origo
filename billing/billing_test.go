package billing_test

import (
	"errors"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/billing"
	"github.com/go-origo/origo/billing/billingtest"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// The tests against databases are in internal/billinge2e, which builds only in the workspace.

func TestFakeKeepsTheContract(t *testing.T) {
	billingtest.Run(t, func(*testing.T) billingtest.Subject {
		p := billing.NewFake(channel.Key{})
		fake := p.(interface {
			OnWebhook(func(http.Header, []byte) error)
			Settle(customerID, checkoutID string, paid bool) error
		})
		return billingtest.Subject{
			Provider: p, Price: "pro", Other: "team", Item: "credits",
			Pay: func(t testing.TB, c billing.Checkout) (header http.Header, body []byte) {
				t.Helper()
				fake.OnWebhook(func(h http.Header, b []byte) error { header, body = h, b; return nil })
				if err := fake.Settle("", c.ID, true); err != nil {
					t.Fatal(err)
				}
				return header, body
			},
		}
	})
}

func TestConfiguration(t *testing.T) {
	stub := func(cfg *origo.Config, _ *origo.Env) {
		origo.Section[billing.Config](cfg).Drivers = []billing.Driver{{
			Name: "stub",
			Open: func(string, string) (billing.Provider, error) { return billing.NewFake(channel.Key{}), nil },
			Validate: func(url, _ string) error {
				if !strings.HasPrefix(url, "stub://") {
					return errors.New("BILLING_URL must start with stub://")
				}
				return nil
			},
		}}
	}
	real := map[string]string{
		"BILLING_DRIVER": "stub", "BILLING_URL": "stub://key", "BILLING_WEBHOOK_SECRET": "s3cret",
		"BILLING_RETURN_URL": "https://app.example.com/billing", "BILLING_PRICES": "pro=price_1,pro=price_2",
	}
	with := func(name, value string) map[string]string {
		env := maps.Clone(real)
		env[name] = value
		return env
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string // empty for an app that starts
	}{
		{"fake in local", map[string]string{"APP_ENV": "local"}, ""},
		{"fake in testing", map[string]string{"APP_ENV": "testing", "BILLING_URL": "http://localhost:3000"}, ""},
		{"fake in production", map[string]string{"APP_ENV": "production"}, "BILLING_DRIVER is fake"},
		{"fake without APP_ENV", nil, "BILLING_DRIVER is fake"},
		{"fake at a bad address", map[string]string{"APP_ENV": "local", "BILLING_URL": "s3cret"}, "BILLING_URL: must be an absolute"},
		{"unknown", with("BILLING_DRIVER", "s3cret"), "use one of fake, stub"},
		{"real", real, ""},
		{"real, bad URL", with("BILLING_URL", "s3cret"), "BILLING_URL must start with stub://"},
		{"real, no secret", with("BILLING_WEBHOOK_SECRET", ""), "BILLING_WEBHOOK_SECRET is required"},
		{"real, no return", with("BILLING_RETURN_URL", ""), "BILLING_RETURN_URL is required"},
		{"bad return", with("BILLING_RETURN_URL", "javascript:s3cret"), "BILLING_RETURN_URL: must be an absolute"},
		{"bad prices", with("BILLING_PRICES", "s3cret"), "BILLING_PRICES must be a list"},
		{"a price with two names", with("BILLING_PRICES", "pro=s3cret,team=s3cret"), "lists a price twice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(tc.env), Configure: stub})
			switch {
			case tc.want == "" && err != nil:
				t.Fatal(err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("New = %v, want %q", err, tc.want)
			case err != nil && strings.Contains(err.Error(), "s3cret"):
				t.Fatalf("New = %v, which quotes a value", err)
			}
		})
	}
}

func FuzzFakeWebhook(f *testing.F) {
	p := billing.NewFake(channel.Key{})
	f.Add("t=1,v1=00", []byte(`{"id":"evt_1"}`))
	f.Add("", []byte{})
	f.Fuzz(func(t *testing.T, signature string, body []byte) {
		if e, err := p.Webhook(http.Header{"Billing-Signature": {signature}}, body, time.Unix(1, 0)); err == nil {
			t.Fatalf("Webhook accepted the forged %+v", e)
		}
	})
}

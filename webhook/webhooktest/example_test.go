package webhooktest_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/webhook"
	"github.com/go-origo/origo/webhook/webhooktest"
)

type paidData struct {
	OrderID int64  `json:"order_id"`
	Status  string `json:"status"`
}

var (
	paid     = webhook.Event[paidData]("order.paid")
	refunded = webhook.Event[paidData]("order.refunded")
)

type payInput struct {
	OrderID int64 `json:"order_id" http:"path=id"`
}

func pay(ctx context.Context, in payInput) (core.NoOutput, core.NoErrors) {
	err := paid.Send(ctx, "team:1", paidData{OrderID: in.OrderID, Status: "paid"})
	return core.NoOutput{}, err
}

func options() origo.Options[core.App] {
	return origo.Options[core.App]{
		Env:      origo.NewEnv(nil),
		Config:   origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		Register: func(a *core.App) { a.HTTP("POST /orders/{id}/pay").Command(pay) },
	}
}

// The test of a command that sends a webhook needs no queue, database, key or network.
func TestPayingSendsAWebhook(t *testing.T) {
	opts, hooks := webhooktest.Isolate(options())
	c := origotest.New(t, opts)
	webhooktest.AssertNothingSent(t, hooks)
	c.HTTP("POST /orders/42/pay").OK()
	webhooktest.AssertSent(t, hooks, paid)
	webhooktest.AssertSent(t, hooks, paid, func(owner string, d paidData) bool { return owner == "team:1" && d.OrderID == 42 })
	webhooktest.AssertNotSent(t, hooks, paid, func(_ string, d paidData) bool { return d.OrderID == 1 })
	webhooktest.AssertNotSent(t, hooks, refunded)
	webhooktest.AssertSentCount(t, hooks, 1)
	hooks.Reset()
	webhooktest.AssertNothingSent(t, hooks)
}

func TestReceiverRefusesAnotherSecret(t *testing.T) {
	probe := &recorder{TB: t}
	r := webhooktest.NewReceiver(probe)
	r.Secret("whsec_c2VjcmV0")
	resp, err := http.Post(r.URL, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 401 || !probe.failed || len(r.Received()) != 0 {
		t.Errorf("status %d, failed %v", resp.StatusCode, probe.failed)
	}
}

type recorder struct {
	testing.TB
	failed bool
}

func (r *recorder) Errorf(string, ...any) { r.failed = true }

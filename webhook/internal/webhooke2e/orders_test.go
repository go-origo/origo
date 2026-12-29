package webhooke2e

import (
	"context"
	"slices"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/schema"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/webhook"
	"github.com/go-origo/origo/webhook/webhooktest"
)

// The code of an app: an order that is paid, and the endpoints of its customers.

type order struct {
	ID        int64
	AccountID string
	Paid      bool
}

type orderPaid struct {
	OrderID int64 `json:"order_id"`
}

var orderPaidHook = webhook.Event[orderPaid]("order.paid")

// eventNames are those that a customer may choose.
var eventNames = []string{orderPaidHook.Name()}

type payInput struct {
	ID int64 `json:"id" http:"path"`
}

func pay(ctx context.Context, in payInput) (core.NoOutput, core.NoErrors) {
	err := db.Transaction(ctx, func(ctx context.Context) error {
		order, err := model.Find[order](ctx, in.ID)
		if err != nil {
			return err
		}
		order.Paid = true
		if err := model.Save(ctx, &order); err != nil {
			return err
		}
		return orderPaidHook.Send(ctx, order.AccountID, orderPaid{OrderID: order.ID})
	})
	return core.NoOutput{}, err
}

// account stands for the customer who is logged in.
type account struct {
	ID string `http:"header=X-Account"`
}

type addEndpoint struct {
	webhook.NewEndpoint
	account
}

type added struct {
	webhook.Endpoint
	Secret string `json:"secret"`
}

func add(ctx context.Context, in addEndpoint) (added, core.Err[webhook.Refused]) {
	for _, name := range in.Events {
		if !slices.Contains(eventNames, name) {
			return added{}, webhook.Refused{Reason: "there is no event " + name}
		}
	}
	ep, secret, err := webhook.CreateEndpoint(ctx, in.ID, in.NewEndpoint)
	return added{ep, secret}, err
}

type endpointInput struct {
	Endpoint string `json:"endpoint" http:"path"`
	account
}

func deliveries(ctx context.Context, in endpointInput) (db.Paginator[webhook.Delivery], core.Err[webhook.NotFound]) {
	out, err := webhook.Deliveries(ctx, in.ID, in.Endpoint, db.Page(1, 50))
	return out, err
}

func ordersOptions() origo.Options[core.App] {
	o := options(map[string]string{"WEBHOOK_ALLOW_PRIVATE": "false"})
	o.Channels = append(o.Channels, web.New(web.Config{}))
	o.Register = func(a *core.App) {
		a.HTTP("POST /orders/{id}/pay").Command(pay)
		a.HTTP("POST /webhooks").Command(add)
		a.HTTP("GET /webhooks/{endpoint}/deliveries").Command(deliveries)
	}
	return o
}

func TestOrders(t *testing.T) {
	o, hooks := webhooktest.Isolate(ordersOptions())
	o, d := dbtest.Isolate(t, o)
	c := origotest.New(t, o)
	if err := d.Setup(func(ctx context.Context) error {
		if err := schema.Create(ctx, "orders", func(t *schema.Blueprint) {
			t.ID()
			t.String("account_id")
			t.Boolean("paid")
		}); err != nil {
			return err
		}
		if err := webhook.CreateTables(ctx); err != nil {
			return err
		}
		return model.Create(ctx, &order{AccountID: "acme"})
	}); err != nil {
		t.Fatal(err)
	}
	c.HTTP("POST /orders/99/pay").Status(500)
	webhooktest.AssertNothingSent(t, hooks)
	c.HTTP("POST /orders/1/pay").OK()
	webhooktest.AssertSent(t, hooks, orderPaidHook, func(owner string, p orderPaid) bool { return owner == "acme" && p.OrderID == 1 })

	acme := origotest.Header("X-Account", "acme")
	save := func(url string) *origotest.Result {
		return c.HTTP("POST /webhooks", acme, origotest.JSON(webhook.NewEndpoint{URL: url, Events: []string{"order.paid"}}))
	}
	var ep added
	save("https://hooks.example.com/origo").OK().Decode(&ep)
	if ep.ID == "" || ep.Secret == "" || ep.URL != "https://hooks.example.com/origo" {
		t.Errorf("added %+v", ep)
	}
	refused := origotest.ErrorIs[webhook.Refused](t, save("https://169.254.169.254/").Status(400))
	if refused.Reason == "" {
		t.Error("the customer is not told why")
	}
	misspelled := origotest.JSON(webhook.NewEndpoint{URL: ep.URL, Events: []string{"order.payd"}})
	if r := origotest.ErrorIs[webhook.Refused](t, c.HTTP("POST /webhooks", acme, misspelled).Status(400)); r.Reason != "there is no event order.payd" {
		t.Errorf("a misspelled event = %+v", r)
	}
	c.HTTP("POST /webhooks", acme, origotest.JSON(map[string]any{})).Status(400).Field("url", "").Field("events", "")
	c.HTTP("GET /webhooks/"+ep.ID+"/deliveries", acme).OK().JSON("total", 0)
	c.HTTP("GET /webhooks/"+ep.ID+"/deliveries", origotest.Header("X-Account", "other")).Status(404).Code("webhook_not_found")
}

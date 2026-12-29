package mailtest_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/mail/mailtest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type customer struct{ Name, Email string }

func (c customer) MailAddress() mail.Address { return mail.NamedAddr(c.Name, c.Email) }

func customerOf(context.Context, int) (customer, error) {
	return customer{"Ada", "ada@example.com"}, nil
}

type orderShipped struct {
	Name    string
	OrderID int
}

func (m orderShipped) Build(context.Context) (mail.Message, error) {
	return mail.Message{Subject: "Your order has shipped", Text: fmt.Sprintf("Hi %s, order %d is on its way.", m.Name, m.OrderID)}, nil
}

func (orderShipped) ShouldQueue() bool { return true }

type shipInput struct {
	OrderID int `json:"order_id" http:"path=id"`
}

func ship(ctx context.Context, in shipInput) (core.NoOutput, core.NoErrors) {
	user, err := customerOf(ctx, in.OrderID)
	if err != nil {
		return core.NoOutput{}, err
	}
	err = mail.To(user).Send(ctx, orderShipped{Name: user.Name, OrderID: in.OrderID})
	return core.NoOutput{}, err
}

func options() origo.Options[core.App] {
	return origo.Options[core.App]{
		Env:      origo.NewEnv(map[string]string{"MAIL_FROM_ADDRESS": "shop@example.com"}),
		Config:   origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		Register: func(a *core.App) { a.HTTP("POST /orders/{id}/ship").Command(ship) },
	}
}

// The test of a command whose email is queued needs no queue, worker or database.
func TestShippingEmailsTheCustomer(t *testing.T) {
	opts, sent := mailtest.Isolate(options())
	c := origotest.New(t, opts)
	c.HTTP("POST /orders/42/ship").OK()
	mailtest.AssertQueued(t, sent, func(m orderShipped, msg mail.Message) bool {
		return m.OrderID == 42 && msg.HasTo("ada@example.com")
	})
}

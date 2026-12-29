package smstest_test

import (
	"context"
	"errors"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/sms"
	"github.com/go-origo/origo/sms/smstest"
	"github.com/go-origo/origo/sms/telnyx"
	"github.com/go-origo/origo/sms/twilio"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type codeInput struct {
	Phone string `json:"phone" validate:"required"`
}

func sendCode(ctx context.Context, in codeInput) (core.NoOutput, core.NoErrors) {
	err := sms.To(in.Phone).Send(ctx, sms.Text("Your code is 913642"))
	return core.NoOutput{}, err
}

type orderShipped struct{}

func (orderShipped) Text() string      { return "Your order has shipped" }
func (orderShipped) ShouldQueue() bool { return true }

func ship(ctx context.Context, in codeInput) (core.NoOutput, core.NoErrors) {
	err := sms.To(in.Phone).Send(ctx, orderShipped{})
	return core.NoOutput{}, err
}

// options are those of an app in production.
func options() origo.Options[core.App] {
	return origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{
			"SMS_DRIVER": "telnyx", "SMS_URL": "telnyx://KEY@default", "SMS_FROM": "+15555550100",
		}),
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[sms.Config](cfg).Drivers = []sms.Driver{telnyx.Driver, twilio.Driver}
		},
		Register: func(a *core.App) {
			a.HTTP("POST /login/code").Command(sendCode)
			a.HTTP("POST /orders/ship").Command(ship)
		},
	}
}

func TestLoginCode(t *testing.T) {
	o, texts := smstest.Isolate(options())
	c := origotest.New(t, o)
	c.HTTP("POST /login/code", origotest.JSON(map[string]string{"phone": "+1 (555) 555-0123"})).OK()
	smstest.AssertSentCount(t, texts, 1)
	smstest.AssertSent(t, texts, "+15555550123", func(m sms.Message) bool { return m.Text == "Your code is 913642" })
}

func TestShippingTextsTheCustomer(t *testing.T) {
	o, texts := smstest.Isolate(options())
	c := origotest.New(t, o)
	c.HTTP("POST /orders/ship", origotest.JSON(map[string]string{"phone": "+15555550123"})).OK()
	smstest.AssertQueued(t, texts, "+15555550123")
}

func TestFailures(t *testing.T) {
	o, texts := smstest.Isolate(options())
	c := origotest.New(t, o)
	c.HTTP("POST /login/code", origotest.JSON(map[string]string{"phone": "555-0123"})).
		Status(400).Category(core.CategoryInvalid).Code("invalid_phone_number")
	texts.FailNext(errors.New("connection refused"))
	c.HTTP("POST /login/code", origotest.JSON(map[string]string{"phone": "+15555550123"})).
		Status(503).Category(core.CategoryUnavailable).Code("sms_unavailable")
	texts.FailNext(&sms.Error{Kind: sms.ErrDelivery, Err: errors.Join(sms.ErrRejected, sms.ErrInvalidNumber)})
	c.HTTP("POST /login/code", origotest.JSON(map[string]string{"phone": "+15555550123"})).
		Status(400).Category(core.CategoryInvalid).Code("invalid_phone_number")
	texts.FailNext(&sms.Error{Kind: sms.ErrDelivery, Err: sms.ErrUnauthorized})
	c.HTTP("POST /login/code", origotest.JSON(map[string]string{"phone": "+15555550123"})).
		Status(500).Category(core.CategoryInternal)
	smstest.AssertNothingSent(t, texts)
}

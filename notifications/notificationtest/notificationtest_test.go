package notificationtest_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/notifications"
	"github.com/go-origo/origo/notifications/notificationtest"
)

type shipped struct{ Order int }

func (shipped) Type() string { return "order.shipped" }
func (shipped) Via(context.Context, any) []string {
	return []string{notifications.ChannelMail, notifications.ChannelDatabase}
}
func (shipped) ToMail(context.Context, any) (mail.Mailable, error) {
	return mail.Message{Text: "Shipped"}, nil
}
func (s shipped) ToDatabase(context.Context, any) (any, error) { return s, nil }

type canceled struct{ shipped }

type user string

func (u user) NotificationKey() string   { return notifications.Key("user", string(u)) }
func (u user) MailAddress() mail.Address { return mail.Addr(string(u) + "@example.com") }

func TestFake(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	var cmd *core.Command[core.NoInput, core.NoOutput]
	var body func(context.Context)
	o, sent := notificationtest.Isolate(origo.Options[core.App]{
		Env:    origo.NewEnv(map[string]string{"MAIL_FROM_ADDRESS": "app@example.com"}),
		Config: origo.Config{Clock: func() time.Time { return now }},
		Routes: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				body(ctx)
				return core.NoOutput{}, nil
			})
		},
	})
	app, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	do := func(f func(context.Context)) {
		t.Helper()
		body = f
		if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
			t.Fatal(err)
		}
	}
	first := func(s shipped) bool { return s.Order == 1 }

	do(func(ctx context.Context) {
		errDown := errors.New("down")
		sent.FailNext(errDown)
		if err := notifications.Route("mail", "x@example.com").Send(ctx, shipped{}); !errors.Is(err, errDown) {
			t.Errorf("FailNext: %v", err)
		}
		notificationtest.AssertNothingSent(t, sent)
		if err := notifications.Send(ctx, user("ana"), shipped{1}); err != nil { // without a database
			t.Error(err)
		}
		if err := notifications.Send(ctx, "nobody", shipped{1}); !errors.Is(err, notifications.ErrNoRoute) {
			t.Errorf("no route: %v", err)
		}
	})
	notificationtest.AssertCount(t, sent, 2)
	notificationtest.AssertSent(t, sent, first)
	notificationtest.AssertSentTo(t, sent, user("ana"), first)
	notificationtest.AssertSentOn[shipped](t, sent, notifications.ChannelDatabase)
	notificationtest.AssertNotSent[canceled](t, sent)
	notificationtest.AssertNotSent(t, sent, func(s shipped) bool { return s.Order == 2 })
	r := sent.Sent()[0]
	if q, ok := r.Message.(mail.Queued); !ok || !q.Message.HasTo("ana@example.com") || !r.At.Equal(now) || r.Recipient != "user:ana" {
		t.Errorf("recorded %+v", r)
	}

	// Queued deliveries are recorded once they run, with their notification.
	sent.Reset()
	anonymous := notifications.Route("mail", "ops@example.com")
	do(func(ctx context.Context) {
		jobs, err := anonymous.Queued(ctx, shipped{3})
		if err != nil {
			t.Error(err)
		}
		notificationtest.AssertNothingSent(t, sent)
		for _, j := range jobs {
			if _, err := notifications.Deliver(ctx, j); err != nil {
				t.Error(err)
			}
		}
	})
	notificationtest.AssertSentTo(t, sent, anonymous, func(s shipped) bool { return s.Order == 3 })
	notificationtest.AssertCount(t, sent, 1)
}

package notificationtest_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/notification"
	"github.com/go-origo/origo/notification/inbox"
	"github.com/go-origo/origo/notification/notificationtest"
)

type shipped struct{ Order int }

func (s shipped) Messages(context.Context, any) (notification.Messages, error) {
	return notification.Messages{
		Mail:     mail.Message{Text: "Shipped"},
		Channels: []any{inbox.Message{Type: "order.shipped", Data: s}},
	}, nil
}

type canceled struct{ shipped }

func (canceled) ShouldQueue() bool { return true }

type user string

func (u user) NotificationKey() string   { return notification.Key("user", string(u)) }
func (u user) MailAddress() mail.Address { return mail.Addr(string(u) + "@example.com") }

func TestFake(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	var cmd *core.Command[core.NoInput, core.NoOutput]
	var body func(context.Context)
	o, sent := notificationtest.Isolate(origo.Options[core.App]{
		Env:    origo.NewEnv(map[string]string{"MAIL_FROM_ADDRESS": "app@example.com"}),
		Config: origo.Config{Clock: func() time.Time { return now }},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[notification.Config](cfg).Channels = []notification.Channel{inbox.Channel}
		},
		Register: func(a *core.App) {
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

	ops := notification.Route("mail", "ops@example.com")
	do(func(ctx context.Context) {
		errDown := errors.New("down")
		sent.FailNext(errDown)
		if err := notification.Send[any](ctx, shipped{}, ops); !errors.Is(err, errDown) {
			t.Errorf("FailNext: %v", err)
		}
		notificationtest.AssertNothingSent(t, sent)
		if err := notification.Send[any](ctx, shipped{1}, user("ana"), "nobody"); err != nil { // without a database
			t.Error(err)
		}
	})
	notificationtest.AssertSentCount(t, sent, 2)
	notificationtest.AssertSent(t, sent, first)
	notificationtest.AssertSentTo(t, sent, user("ana"), first)
	notificationtest.AssertSentOn[shipped](t, sent, "inbox")
	notificationtest.AssertNotSent[canceled](t, sent)
	notificationtest.AssertNotSent(t, sent, func(s shipped) bool { return s.Order == 2 })
	r := sent.Sent()[0]
	if q, ok := r.Message.(mail.Queued); !ok || !q.Message.HasTo("ana@example.com") || !r.CreatedAt.Equal(now) || r.Recipient != "user:ana" || r.User != user("ana") {
		t.Errorf("recorded %+v", r)
	}

	sent.Reset()
	do(func(ctx context.Context) {
		if err := notification.Send[any](ctx, canceled{shipped{3}}, user("ana"), ops); err != nil {
			t.Error(err)
		}
		if err := notification.SendNow[any](ctx, canceled{shipped{4}}, ops); err != nil {
			t.Error(err)
		}
	})
	third := func(c canceled) bool { return c.Order == 3 }
	notificationtest.AssertQueuedCount(t, sent, 3)
	notificationtest.AssertQueued(t, sent, third)
	notificationtest.AssertQueuedTo(t, sent, user("ana"), third)
	notificationtest.AssertQueuedTo(t, sent, ops, third)
	notificationtest.AssertSentCount(t, sent, 1)
	notificationtest.AssertSentTo(t, sent, ops, func(c canceled) bool { return c.Order == 4 })
	if q := sent.Queued(); q[0].ID != q[1].ID || q[0].ID == q[2].ID {
		t.Errorf("IDs of %+v", q)
	}
}

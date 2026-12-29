package core

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/go-origo/origo/internal/channel"
)

type queuedPayload struct {
	ID int `json:"id"`
}

func TestQueuedListeners(t *testing.T) {
	event := Event[queuedPayload]("orders.paid")
	app := New(App{}, &testChannel{name: "queue"})
	var direct int
	app.ConnectEvent(channel.Key{}, event, "queue", "orders.invoice").Command(func(context.Context, struct{ queuedPayload }) (NoOutput, NoErrors) {
		t.Error("a queued listener ran in the dispatch")
		return NoOutput{}, nil
	})
	app.ON(event).Command(func(context.Context, queuedPayload) (NoOutput, NoErrors) {
		direct++
		return NoOutput{}, nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	built, err := app.BuiltApp(channel.Key{})
	if err != nil {
		t.Fatal(err)
	}
	// Outside a command, as a worker does.
	ctx := built.AppContext(channel.Key{}, t.Context())
	if err := event.Dispatch(ctx, queuedPayload{1}); err == nil {
		t.Error("Dispatch without a queue succeeded")
	}
	var queued []any
	fail := errors.New("no database")
	built.QueueListeners(channel.Key{}, func(_ context.Context, l *Info, in any) error {
		if queued = append(queued, in); l.Address("queue") != "orders.invoice" {
			t.Errorf("listener %q", l.Address("queue"))
		}
		return fail
	})
	if err := event.Dispatch(ctx, queuedPayload{2}); !errors.Is(err, fail) || direct != 0 {
		t.Errorf("Dispatch = %v after %d direct listeners", err, direct)
	}
	fail = nil
	if err := event.Dispatch(ctx, queuedPayload{3}); err != nil || direct != 1 {
		t.Errorf("Dispatch = %v after %d direct listeners", err, direct)
	}
	// A job that ran in the dispatch and failed was taken.
	boom := errors.New("boom")
	fail = channel.JobError{Err: boom}
	if err := event.Dispatch(ctx, queuedPayload{4}); !errors.Is(err, boom) || direct != 2 {
		t.Errorf("Dispatch = %v after %d direct listeners", err, direct)
	}
	queued = queued[:2]
	if !slices.Equal(queued, []any{struct{ queuedPayload }{queuedPayload{2}}, struct{ queuedPayload }{queuedPayload{3}}}) {
		t.Errorf("queued %v", queued)
	}
}

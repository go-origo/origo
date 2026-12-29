package core

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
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
	app.ListenQueued(channel.Key{}, event, "orders.invoice").Command(func(context.Context, struct{ queuedPayload }) (NoOutput, NoErrors) {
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

func TestQueuedListenerErrors(t *testing.T) {
	k := channel.Key{}
	job := func(a *App, name string) *App { return a.Connect(k, "queue", name) }
	queued := func(a *App, ev EventSpec, name string) *App { return a.ListenQueued(k, ev, name) }
	for name, tc := range map[string]struct {
		reg  func(a *App)
		want string
	}{
		"ON then QUEUE":   {func(a *App) { job(a.ON(testCreated), "a.b").Command(emptyCommand) }, `ON and QUEUE can't share a chain, its branches included: write ONQUEUED(event, "name")`},
		"QUEUE then ON":   {func(a *App) { job(a, "a.b").ON(testCreated).Command(emptyCommand) }, "ON and QUEUE can't share a chain"},
		"ON on a branch":  {func(a *App) { job(a.ON(testCreated).Branch(), "a.b").Command(emptyCommand) }, "ON and QUEUE can't share a chain"},
		"QUEUE prefix":    {func(a *App) { job(a, "a").Branch().ON(testCreated).Command(emptyCommand) }, "ON and QUEUE can't share a chain"},
		"both on branch":  {func(a *App) { job(a.ON(testCreated), "a").Branch().Command(emptyCommand) }, "ON and QUEUE can't share a chain"},
		"two branches up": {func(a *App) { job(a.ON(testCreated).Branch().Branch(), "a.b").Command(emptyCommand) }, "ON and QUEUE can't share a chain"},
		"with HTTP":       {func(a *App) { job(a.HTTP("POST /x").ON(testCreated), "a.b").Command(emptyCommand) }, "ON and QUEUE can't share a chain"},
		"stream": {func(a *App) {
			job(a.ON(testCreated), "a.b").Stream(func(context.Context, NoInput, *Stream[int]) NoErrors { return nil })
		}, "ON and QUEUE can't share a chain"},

		"ON and ONQUEUED":        {func(a *App) { queued(a.ON(testUpdated), testCreated, "a.b").Command(emptyCommand) }, "ON and ONQUEUED can't share a chain"},
		"ONQUEUED and ON":        {func(a *App) { queued(a, testCreated, "a.b").ON(testUpdated).Command(emptyCommand) }, "ON and ONQUEUED can't share a chain"},
		"ONQUEUED under ON":      {func(a *App) { queued(a.ON(testUpdated).Branch(), testCreated, "a.b").Command(emptyCommand) }, "ON and ONQUEUED can't share a chain"},
		"two ONQUEUED":           {func(a *App) { queued(queued(a, testCreated, "a.b"), testUpdated, "a.c").Command(emptyCommand) }, "ONQUEUED is already in this chain"},
		"ONQUEUED then QUEUE":    {func(a *App) { job(queued(a, testCreated, "a.b"), "a.c").Command(emptyCommand) }, "ONQUEUED is already in this chain"},
		"QUEUE then ONQUEUED":    {func(a *App) { queued(job(a, "a.b"), testCreated, "a.c").Command(emptyCommand) }, "QUEUE is already in this chain"},
		"ONQUEUED before Branch": {func(a *App) { queued(a, testCreated, "a").Branch().Command(emptyCommand) }, "ONQUEUED cannot be used before Branch"},
		"empty name":             {func(a *App) { queued(a, testCreated, "").Command(emptyCommand) }, `ONQUEUED("") isn't an address such as "emails.welcome"`},
		"nil event":              {func(a *App) { queued(a, nil, "a.b").Command(emptyCommand) }, "the event is nil"},
		"invalid event":          {func(a *App) { queued(a, Event[int]("a/b"), "a.b").Command(emptyCommand) }, "invalid event name"},
		"other payload": {func(a *App) {
			queued(a, testCreated, "a.b").Command(func(context.Context, struct{ Total float64 }) (NoOutput, NoErrors) { return NoOutput{}, nil })
		}, "does not match listener input"},
		"an output": {func(a *App) {
			queued(a, testCreated, "a.b").Command(func(context.Context, pubEvent) (int, NoErrors) { return 1, nil })
		}, "must return core.NoOutput"},
		"Subscribe": {func(a *App) { queued(a, testCreated, "a.b").WS("x").Subscribe(testCreated, emptyCommand) }, "Subscribe only supports WS, not ONQUEUED"},
		"Handler":   {func(a *App) { queued(a, testCreated, "a.b").HTTP("GET /x").Handler(http.NotFoundHandler()) }, "Handler only supports HTTP, not ONQUEUED"},
	} {
		app := New(App{}, &testChannel{name: "queue"}, &testChannel{name: "http"}, &testChannel{name: "ws"})
		tc.reg(app)
		if err := app.Build(); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "queued_listener_test.go:") {
			t.Errorf("%s: Build = %v, want %q", name, err, tc.want)
		}
	}

	app := New(App{})
	queued(app, testCreated, "a.b").Command(emptyCommand)
	requireError(t, app.Build(), "the app doesn't have the channel QUEUE: add queue.New to Channels")
}

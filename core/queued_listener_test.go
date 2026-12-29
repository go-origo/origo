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
	app.Connect(channel.Key{}, "queue", "orders.invoice", NewListenOption(channel.Key{}, event)).Command(func(context.Context, struct{ queuedPayload }) (NoOutput, NoErrors) {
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
	queued := func(a *App, ev EventSpec, name string) *App {
		return a.Connect(k, "queue", name, NewListenOption(k, ev))
	}
	for name, tc := range map[string]struct {
		reg  func(a *App)
		want string
	}{
		"ON then QUEUE":   {func(a *App) { job(a.ON(testCreated), "a.b").Command(emptyCommand) }, `ON and QUEUE can't share a chain, also when ON is on a branch above: write QUEUE("a.b", queue.When(event)) for a listener`},
		"QUEUE then ON":   {func(a *App) { job(a, "a.b").ON(testCreated).Command(emptyCommand) }, "ON and QUEUE can't share a chain"},
		"ON on a branch":  {func(a *App) { job(a.ON(testCreated).Branch(), "a.b").Command(emptyCommand) }, "ON and QUEUE can't share a chain"},
		"both on branch":  {func(a *App) { job(a.ON(testCreated), "a").Branch().Command(emptyCommand) }, `write QUEUE("name", queue.When(event))`},
		"two branches up": {func(a *App) { job(a.ON(testCreated).Branch().Branch(), "a.b").Command(emptyCommand) }, "ON and QUEUE can't share a chain"},
		"with HTTP":       {func(a *App) { job(a.HTTP("POST /x").ON(testCreated), "a.b").Command(emptyCommand) }, "ON and QUEUE can't share a chain"},
		"stream": {func(a *App) {
			job(a.ON(testCreated), "a.b").Stream(func(context.Context, NoInput, *Stream[int]) NoErrors { return nil })
		}, "ON and QUEUE can't share a chain"},

		"ON then When":  {func(a *App) { queued(a.ON(testUpdated), testCreated, "a.b").Command(emptyCommand) }, "ON and QUEUE can't share a chain"},
		"When then ON":  {func(a *App) { queued(a, testCreated, "a.b").ON(testUpdated).Command(emptyCommand) }, "ON and QUEUE can't share a chain"},
		"When under ON": {func(a *App) { queued(a.ON(testUpdated).Branch(), testCreated, "a.b").Command(emptyCommand) }, "ON and QUEUE can't share a chain"},
		"two QUEUE with When": {func(a *App) {
			queued(queued(a, testCreated, "a.b"), Event[int]("other"), "a.c").Command(func(context.Context, pubEvent) (NoOutput, NoErrors) { return NoOutput{}, nil })
		}, "QUEUE is already in this chain"},
		"When then QUEUE": {func(a *App) { job(queued(a, testCreated, "a.b"), "a.c").Command(emptyCommand) }, "QUEUE is already in this chain"},
		"QUEUE then When": {func(a *App) {
			queued(job(a, "a.b"), testCreated, "a.c").Command(func(context.Context, NoInput) (int, NoErrors) { return 1, nil })
		}, "QUEUE is already in this chain"},
		"When before Branch": {func(a *App) { queued(a, testCreated, "a").Branch().Command(emptyCommand) }, "queue.When cannot be used before Branch"},
		"empty option": {func(a *App) {
			a.Connect(k, "queue", "a.b", NewListenOption(k, testCreated), ChannelOption{}).Command(emptyCommand)
		}, "QUEUE option 1 is empty"},
		"on a closed chain": {func(a *App) {
			chain := a.HTTP("GET /x")
			chain.Command(emptyCommand)
			queued(chain, nil, "a.b")
		}, "is already closed"},
		"empty name": {func(a *App) { queued(a, testCreated, "").Command(emptyCommand) }, `QUEUE("") isn't an address such as "emails.welcome"`},
		"twice": {func(a *App) {
			a.Connect(k, "queue", "a.b", NewListenOption(k, testCreated), NewListenOption(k, testCreated)).Command(emptyCommand)
		}, `the command listens to "todo.created" twice`},
		"nil event":     {func(a *App) { queued(a, nil, "a.b").Command(emptyCommand) }, "the event is nil"},
		"invalid event": {func(a *App) { queued(a, Event[int]("a/b"), "a.b").Command(emptyCommand) }, "invalid event name"},
		"other payload": {func(a *App) {
			queued(a, testCreated, "a.b").Command(func(context.Context, struct {
				Total float64 `json:"total"`
			}) (NoOutput, NoErrors) {
				return NoOutput{}, nil
			})
		}, "does not match listener input"},
		"an output": {func(a *App) {
			queued(a, testCreated, "a.b").Command(func(context.Context, pubEvent) (int, NoErrors) { return 1, nil })
		}, "must return core.NoOutput"},
		"Subscribe": {func(a *App) { queued(a, testCreated, "a.b").WS("x").Subscribe(testCreated, emptyCommand) }, "Subscribe only supports WS, not QUEUE"},
		"Handler":   {func(a *App) { queued(a, testCreated, "a.b").HTTP("GET /x").Handler(http.NotFoundHandler()) }, "Handler only supports HTTP, not QUEUE"},
	} {
		app := New(App{}, &testChannel{name: "queue"}, &testChannel{name: "http"}, &testChannel{name: "ws"})
		tc.reg(app)
		if err := app.Build(); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "queued_listener_test.go:") {
			t.Errorf("%s: Build = %v, want %q", name, err, tc.want)
		} else if strings.Contains(err.Error(), "\n") {
			t.Errorf("%s: one mistake gives more than one error:\n%v", name, err)
		}
	}

	app := New(App{})
	queued(app, testCreated, "a.b").Command(emptyCommand)
	requireError(t, app.Build(), "the app doesn't have the channel QUEUE: add queue.New to Channels")
}

// The job prefix of a branch names no job, so a listener under it still runs at once.
func TestListenerUnderQueuePrefix(t *testing.T) {
	app := New(App{}, &testChannel{name: "queue"})
	ran := 0
	app.Connect(channel.Key{}, "queue", "orders").Branch().ON(testCreated).Command(func(context.Context, NoInput) (NoOutput, NoErrors) {
		ran++
		return NoOutput{}, nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	built := app.Built(channel.Key{})
	built.QueueListeners(channel.Key{}, func(context.Context, *Info, any) error {
		t.Error("the listener was queued")
		return nil
	})
	if err := testCreated.Dispatch(built.AppContext(channel.Key{}, t.Context()), pubEvent{}); err != nil || ran != 1 {
		t.Errorf("ran %d times, %v", ran, err)
	}
}

package core

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

type pubEvent struct {
	ID   int           `json:"id"`
	Name string        `json:"name"`
	Span time.Duration `json:"span"`
}

var (
	testCreated = Event[pubEvent]("todo.created")
	testUpdated = KeyedEvent[pubEvent]("todo.updated")
)

func TestEventAndKeyedEventDispatchToBroker(t *testing.T) {
	hub := NewMemoryBroker()
	events, err := NewEvents(hub, testCreated, testUpdated)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithEvents(t.Context(), events)
	var gotCreated, gotUpdated []byte
	unsub1, err := hub.Subscribe(t.Context(), "todo.created", func(b []byte) { gotCreated = append([]byte(nil), b...) })
	if err != nil {
		t.Fatal(err)
	}
	defer unsub1()
	unsub2, err := hub.Subscribe(t.Context(), "todo.updated/7", func(b []byte) { gotUpdated = append([]byte(nil), b...) })
	if err != nil {
		t.Fatal(err)
	}
	defer unsub2()

	if err := testCreated.Dispatch(ctx, pubEvent{ID: 1, Name: "Milk", Span: 5 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if err := testUpdated.Dispatch(ctx, "7", pubEvent{ID: 7, Name: "Eggs", Span: 2 * time.Minute}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotCreated), `"name":"Milk"`) || !strings.Contains(string(gotCreated), `"span":"5s"`) {
		t.Fatalf("created payload = %s", gotCreated)
	}
	if !strings.Contains(string(gotUpdated), `"id":7`) || !strings.Contains(string(gotUpdated), `"span":"2m0s"`) {
		t.Fatalf("updated payload = %s", gotUpdated)
	}

	if err := testCreated.Dispatch(t.Context(), pubEvent{}); err == nil {
		t.Error("expected error for missing dispatcher")
	}
	if err := testUpdated.Dispatch(ctx, "", pubEvent{}); err == nil {
		t.Error("expected error for empty key")
	}
	if err := Event[int]("bad/event").Dispatch(ctx, 1); err == nil {
		t.Error("expected error for slash in event name")
	}
	silent, err := NewEvents(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := testCreated.Dispatch(WithEvents(t.Context(), silent), pubEvent{ID: 2}); err != nil {
		t.Errorf("no-op Events returned %v", err)
	}
}

func TestOnListenersDirectEmbeddedExtOnlyAndMiddleware(t *testing.T) {
	type mailer struct {
		sent []string
	}
	type welcomeIn struct {
		pubEvent
		Mail *mailer `ext:"mailer"`
	}
	type cacheIn struct {
		Tag string `ext:"tag"`
	}

	m := &mailer{}
	app := New(App{})
	app.Decorate("mailer", m)
	app.Decorate("tag", "v1")

	var order []string
	traced := app.With(func(ctx context.Context, _ NoInput, next Next) NoErrors {
		order = append(order, "mw")
		return next(ctx)
	}).Branch()

	// Direct payload listener.
	traced.ON(testCreated).Command(func(_ context.Context, ev pubEvent) (NoOutput, NoErrors) {
		order = append(order, "direct:"+ev.Name)
		return NoOutput{}, nil
	})
	// Embedded payload + ext dependency listener.
	traced.ON(testCreated).Command(func(_ context.Context, in welcomeIn) (NoOutput, NoErrors) {
		order = append(order, "embedded:"+in.Name)
		in.Mail.sent = append(in.Mail.sent, in.Name)
		return NoOutput{}, nil
	})
	// Payload-agnostic NoInput listener on a branch.
	onCreated := traced.ON(testCreated).Branch()
	onCreated.Command(func(context.Context, NoInput) (NoOutput, NoErrors) {
		order = append(order, "noinput")
		return NoOutput{}, nil
	})
	// Ext-only listener listening to both unkeyed and keyed events.
	traced.ON(testCreated).ON(testUpdated).Command(func(_ context.Context, in cacheIn) (NoOutput, NoErrors) {
		order = append(order, "extonly:"+in.Tag)
		return NoOutput{}, nil
	})

	type createIn struct {
		Name string `json:"name"`
	}
	createCmd := traced.Command(func(ctx context.Context, in createIn) (pubEvent, NoErrors) {
		ev := pubEvent{ID: 7, Name: in.Name}
		if err := testCreated.Dispatch(ctx, ev); err != nil {
			return pubEvent{}, err
		}
		if err := testUpdated.Dispatch(ctx, "7", ev); err != nil {
			return pubEvent{}, err
		}
		return ev, nil
	})

	// Dispatch before Build fails closed.
	if err := testCreated.Dispatch(WithEvents(t.Context(), app.Events()), pubEvent{}); err == nil || !strings.Contains(err.Error(), "Build first") {
		t.Fatalf("Dispatch before Build = %v", err)
	}

	var inspected [][]string
	app.OnBuild(func(info *Info) error {
		if evs := info.Events(); len(evs) > 0 {
			inspected = append(inspected, evs)
		}
		return nil
	})

	requireBuild(t, app)
	if len(inspected) != 4 {
		t.Fatalf("OnBuild saw %d event listeners, want 4: %v", len(inspected), inspected)
	}

	if _, err := createCmd.Call(t.Context(), createIn{Name: "Milk"}); err != nil {
		t.Fatal(err)
	}
	wantOrder := []string{
		"mw", // createCmd
		"mw", "direct:Milk",
		"mw", "embedded:Milk",
		"mw", "noinput",
		"mw", "extonly:v1",
		"mw", "extonly:v1", // testUpdated
	}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("order = %v, want %v", order, wantOrder)
	}
	if !slices.Equal(m.sent, []string{"Milk"}) {
		t.Fatalf("mailer sent = %v, want [Milk]", m.sent)
	}
}

func TestOnListenerErrorJoinsAndStillBroadcasts(t *testing.T) {
	hub := NewMemoryBroker()
	app := New(App{}, &subCaptureChannel{})
	app.Events().broker = hub
	app.WS("todo.created").Subscribe(testCreated, func(context.Context, NoInput) (NoOutput, NoErrors) { return NoOutput{}, nil })
	sentinel := errors.New("mailer down")
	var secondRan bool

	app.ON(testCreated).Command(func(context.Context, pubEvent) (NoOutput, NoErrors) {
		return NoOutput{}, sentinel
	})
	app.ON(testCreated).Command(func(context.Context, pubEvent) (NoOutput, NoErrors) {
		secondRan = true
		return NoOutput{}, nil
	})
	requireBuild(t, app)

	var gotBroker []byte
	unsub, err := hub.Subscribe(t.Context(), "todo.created", func(b []byte) { gotBroker = append([]byte(nil), b...) })
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	err = testCreated.Dispatch(WithEvents(t.Context(), app.Events()), pubEvent{ID: 3, Name: "Bread"})
	if !errors.Is(err, sentinel) {
		t.Fatalf("Dispatch err = %v, want sentinel", err)
	}
	if !secondRan {
		t.Error("second listener did not run after first listener failed")
	}
	if !strings.Contains(string(gotBroker), `"name":"Bread"`) {
		t.Fatalf("broker payload = %s, want Bread", gotBroker)
	}
}

func TestMemoryBrokerUnsubscribeInsideDeliverAndRace(t *testing.T) {
	hub := NewMemoryBroker()
	var unsub func()
	var count atomic.Int32
	var err error
	unsub, err = hub.Subscribe(t.Context(), "ev", func([]byte) {
		count.Add(1)
		unsub()
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.Publish(t.Context(), "ev", []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := hub.Publish(t.Context(), "ev", []byte("2")); err != nil {
		t.Fatal(err)
	}
	if count.Load() != 1 {
		t.Fatalf("count = %d, want 1", count.Load())
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 25 {
				u, err := hub.Subscribe(t.Context(), "race", func([]byte) {})
				if err != nil {
					t.Errorf("Subscribe: %v", err)
					return
				}
				_ = hub.Publish(t.Context(), "race", []byte(`{"ok":true}`))
				u()
				u()
			}
		})
	}
	wg.Wait()
}

type countingBroker struct {
	inner     *MemoryBroker
	subCalls  atomic.Int32
	unsubCall atomic.Int32
	subErr    atomic.Bool
}

func newCountingBroker() *countingBroker {
	return &countingBroker{inner: NewMemoryBroker()}
}

func (c *countingBroker) Publish(ctx context.Context, topic string, data []byte) error {
	return c.inner.Publish(ctx, topic, data)
}

func (c *countingBroker) Subscribe(ctx context.Context, topic string, deliver func([]byte)) (func(), error) {
	c.subCalls.Add(1)
	if c.subErr.Load() {
		return nil, errors.New("remote unavailable")
	}
	u, err := c.inner.Subscribe(ctx, topic, deliver)
	if err != nil {
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			c.unsubCall.Add(1)
			u()
		})
	}, nil
}

func TestFanoutSharesOneRemoteSubscription(t *testing.T) {
	remote := newCountingBroker()
	fan := Fanout(remote)

	var got1, got2 atomic.Int32
	u1, err := fan.Subscribe(t.Context(), "t", func([]byte) { got1.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	u2, err := fan.Subscribe(t.Context(), "t", func([]byte) { got2.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	if remote.subCalls.Load() != 1 {
		t.Fatalf("remote.Subscribe calls = %d, want 1", remote.subCalls.Load())
	}

	if err := fan.Publish(t.Context(), "t", []byte("hi")); err != nil {
		t.Fatal(err)
	}
	if got1.Load() != 1 || got2.Load() != 1 {
		t.Fatalf("got1=%d got2=%d, want 1, 1", got1.Load(), got2.Load())
	}

	u1()
	if remote.unsubCall.Load() != 0 {
		t.Fatalf("remote unsubscribed early: %d", remote.unsubCall.Load())
	}
	if err := fan.Publish(t.Context(), "t", []byte("hi2")); err != nil {
		t.Fatal(err)
	}
	if got1.Load() != 1 || got2.Load() != 2 {
		t.Fatalf("after u1: got1=%d got2=%d, want 1, 2", got1.Load(), got2.Load())
	}

	u2()
	u2()
	if remote.unsubCall.Load() != 1 {
		t.Fatalf("remote unsub calls = %d, want 1", remote.unsubCall.Load())
	}

	remote.subErr.Store(true)
	if _, err := fan.Subscribe(t.Context(), "t", func([]byte) {}); err == nil {
		t.Fatal("expected remote subscribe error")
	}
}

func TestFanoutConcurrentSubscribers(t *testing.T) {
	remote := newCountingBroker()
	fan := Fanout(remote)

	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			u, err := fan.Subscribe(t.Context(), "shared", func([]byte) {})
			if err != nil {
				t.Errorf("Subscribe: %v", err)
				return
			}
			_ = fan.Publish(t.Context(), "shared", []byte("x"))
			u()
		})
	}
	wg.Wait()
	if remote.subCalls.Load() != remote.unsubCall.Load() {
		t.Fatalf("subCalls=%d != unsubCalls=%d", remote.subCalls.Load(), remote.unsubCall.Load())
	}
}

func TestSubscribeAndOnBuildValidation(t *testing.T) {
	okUnkeyed := func(context.Context, NoInput) (NoOutput, NoErrors) { return NoOutput{}, nil }
	okKeyed := func(context.Context, NoInput) (string, NoErrors) { return "k", nil }

	type wrongPayload struct {
		Other string `json:"other"`
	}
	type extraFieldIn struct {
		pubEvent
		Extra string `json:"extra"`
	}

	tests := []struct {
		name string
		reg  func(*App)
		want string
	}{
		{"nil event in Subscribe", func(a *App) { a.WS("x").Subscribe(nil, okUnkeyed) }, "event is nil"},
		{"nil authorizer", func(a *App) {
			a.WS("x").Subscribe(testCreated, (func(context.Context, NoInput) (NoOutput, NoErrors))(nil))
		}, "authorizer is nil"},
		{"slash in event", func(a *App) { a.WS("x").Subscribe(Event[int]("a/b"), okUnkeyed) }, "invalid event name"},
		{"dollar in event", func(a *App) { a.WS("x").Subscribe(Event[int]("$bad"), okUnkeyed) }, "invalid event name"},
		{"unkeyed wrong return", func(a *App) { a.WS("x").Subscribe(testCreated, okKeyed) }, "returning core.NoOutput"},
		{"keyed wrong return", func(a *App) { a.WS("x").Subscribe(testUpdated, okUnkeyed) }, "returning string"},
		{"no ws address", func(a *App) { a.Subscribe(testCreated, okUnkeyed) }, "Subscribe requires WS"},
		{"http not supported", func(a *App) { a.HTTP("GET /x").WS("x").Subscribe(testCreated, okUnkeyed) }, "only supports WS, not HTTP"},
		{"duplicate ws sub", func(a *App) {
			a.WS("x").Subscribe(testCreated, okUnkeyed)
			a.WS("x").Subscribe(testCreated, okUnkeyed)
		}, "subscription is already used"},
		{"nil event in On", func(a *App) { a.ON(nil).Command(okUnkeyed) }, "event is nil"},
		{"invalid event in On", func(a *App) { a.ON(Event[int]("a/b")).Command(okUnkeyed) }, "invalid event name"},
		{"ON combined with Subscribe", func(a *App) { a.ON(testCreated).WS("x").Subscribe(testCreated, okUnkeyed) }, "Subscribe cannot be combined with ON"},
		{"On listener non-NoOutput", func(a *App) {
			a.ON(testCreated).Command(func(context.Context, pubEvent) (int, NoErrors) { return 1, nil })
		}, "must return core.NoOutput"},
		{"On listener mismatched input", func(a *App) {
			a.ON(testCreated).Command(func(context.Context, wrongPayload) (NoOutput, NoErrors) { return NoOutput{}, nil })
		}, "does not match listener input"},
		{"On listener embedded with extra normal field", func(a *App) {
			a.ON(testCreated).Command(func(context.Context, extraFieldIn) (NoOutput, NoErrors) { return NoOutput{}, nil })
		}, "does not match listener input"},
		{"duplicate On on same command", func(a *App) {
			a.ON(testCreated).ON(testCreated).Command(okUnkeyed)
		}, `the command listens to "todo.created" twice`},
		{"conflicting event types across On and Subscribe", func(a *App) {
			a.ON(Event[pubEvent]("same")).Command(okUnkeyed)
			a.WS("same").Subscribe(Event[wrongPayload]("same"), okUnkeyed)
		}, `event "same" conflicts`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := New(App{}, &testChannel{name: "ws"}, &testChannel{name: "http"})
			tc.reg(app)
			if err := app.Build(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Build = %v, want substring %q", err, tc.want)
			}
		})
	}

	t.Run("OnBuild runs on subscriptions", func(t *testing.T) {
		app := New(App{}, &testChannel{name: "ws"})
		app.OnBuild(func(info *Info) error {
			if _, ok := info.Value("public"); !ok {
				return errors.New("missing public marker")
			}
			return nil
		})
		app.WS("todo.created").Subscribe(testCreated, okUnkeyed)
		if err := app.Build(); err == nil || !strings.Contains(err.Error(), "missing public marker") {
			t.Fatalf("Build = %v, want OnBuild failure", err)
		}
	})

	t.Run("branch and WithWS with only subscriptions build cleanly", func(t *testing.T) {
		var builtSubs []*Subscription
		ch := &subCaptureChannel{onAttach: func(b *Built) { builtSubs = b.Subscriptions }}
		app := New(App{}, ch)
		wsBranch := app.WS("todos").WithWS(func(ctx context.Context, _ NoInput, next Next) NoErrors { return next(ctx) }).Branch()
		wsBranch.WS("created").Subscribe(testCreated, okUnkeyed)
		wsBranch.WS("updated").Subscribe(testUpdated, okKeyed)
		if err := app.Build(); err != nil {
			t.Fatal(err)
		}
		if len(builtSubs) != 2 || builtSubs[0].Authorizer.Address("ws") != "todos.created" || !builtSubs[1].Keyed {
			t.Fatalf("builtSubs = %+v", builtSubs)
		}
	})
}

type subCaptureChannel struct {
	onAttach func(*Built)
}

func (*subCaptureChannel) Name() string { return "ws" }
func (c *subCaptureChannel) Attach(_ channel.Key, b *Built) error {
	if c.onAttach != nil {
		c.onAttach(b)
	}
	return nil
}

func TestFanoutFirstSubscriberCancelDoesNotKillSharedRemote(t *testing.T) {
	inner := NewMemoryBroker()
	var remoteCtxCanceled atomic.Bool
	remote := &ctxAwareBroker{
		inner: inner,
		onCtxDone: func() {
			remoteCtxCanceled.Store(true)
		},
	}
	fan := Fanout(remote)

	ctx1, cancel1 := context.WithCancel(t.Context())
	unsub1, err := fan.Subscribe(ctx1, "events", func([]byte) {})
	if err != nil {
		t.Fatal(err)
	}
	var got2 []byte
	unsub2, err := fan.Subscribe(t.Context(), "events", func(b []byte) { got2 = append([]byte(nil), b...) })
	if err != nil {
		t.Fatal(err)
	}
	cancel1()
	unsub1()
	if remoteCtxCanceled.Load() {
		t.Fatal("remote subscription context was canceled while subscriber 2 is still active")
	}
	if err := fan.Publish(t.Context(), "events", []byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	if string(got2) != `{"ok":true}` {
		t.Fatalf("got2 = %q, want {\"ok\":true}", got2)
	}
	unsub2()
	if !remoteCtxCanceled.Load() {
		t.Fatal("remote subscription context was not canceled after last subscriber unsubscribed")
	}
}

type ctxAwareBroker struct {
	inner     *MemoryBroker
	onCtxDone func()
}

func (b *ctxAwareBroker) Publish(ctx context.Context, topic string, data []byte) error {
	return b.inner.Publish(ctx, topic, data)
}

func (b *ctxAwareBroker) Subscribe(ctx context.Context, topic string, deliver func([]byte)) (func(), error) {
	unsub, err := b.inner.Subscribe(ctx, topic, deliver)
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			b.onCtxDone()
		case <-done:
		}
	}()
	return func() {
		if ctx.Err() != nil {
			b.onCtxDone()
		}
		close(done)
		unsub()
	}, nil
}

func TestErrorIdentitySubscribe(t *testing.T) {
	value := identityFailure{Key: "value"}
	wrapped := wrapTestFailure(&identityFailure{Key: "pointer"})
	sentinel := errors.New("untyped")

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"nil", nil}, {"value", value}, {"wrapped", wrapped}, {"sentinel", sentinel},
	} {
		t.Run("no_input/"+tc.name, func(t *testing.T) {
			var captured *Subscription
			ch := &subCaptureChannel{onAttach: func(b *Built) {
				if len(b.Subscriptions) > 0 {
					captured = b.Subscriptions[0]
				}
			}}
			app := New(App{}, ch)
			var got error
			app.With(func(ctx context.Context, _ NoInput, next Next) NoErrors {
				got = next(ctx)
				return got
			}).WS("todo.created").Subscribe(testCreated, func(context.Context, NoInput) (NoOutput, Err[identityFailure]) {
				return NoOutput{}, tc.err
			})
			requireBuild(t, app)
			_, public := captured.Authorizer.Run(channel.Key{}, t.Context(), "ws", channel.Request{})
			if tc.err == value || tc.err == wrapped {
				e, ok := errors.AsType[*Error](public)
				if !ok || e.Code != "identity_failure" {
					t.Fatalf("unexpected translated error %#v", public)
				}
			}
			if got != tc.err || !errors.Is(got, tc.err) {
				t.Fatalf("got %T(%v), want %T(%v)", got, got, tc.err, tc.err)
			}
		})

		t.Run("typed_input/"+tc.name, func(t *testing.T) {
			type keyIn struct {
				ID string `json:"id"`
			}
			var captured *Subscription
			ch := &subCaptureChannel{onAttach: func(b *Built) {
				if len(b.Subscriptions) > 0 {
					captured = b.Subscriptions[0]
				}
			}}
			app := New(App{}, ch)
			var got error
			app.With(func(ctx context.Context, _ NoInput, next Next) NoErrors {
				got = next(ctx)
				return got
			}).WS("todo.updated").Subscribe(testUpdated, func(_ context.Context, in keyIn) (string, Err[identityFailure]) {
				return in.ID, tc.err
			})
			requireBuild(t, app)
			_, public := captured.Authorizer.Run(channel.Key{}, t.Context(), "ws", channel.Request{})
			if tc.err == value || tc.err == wrapped {
				e, ok := errors.AsType[*Error](public)
				if !ok || e.Code != "identity_failure" {
					t.Fatalf("unexpected translated error %#v", public)
				}
			}
			if got != tc.err || !errors.Is(got, tc.err) {
				t.Fatalf("got %T(%v), want %T(%v)", got, got, tc.err, tc.err)
			}
		})
	}
}

type failingPublisher struct {
	*MemoryBroker
	err error
}

func (b failingPublisher) Publish(context.Context, string, []byte) error { return b.err }

func TestDispatchJoinsListenerAndBrokerErrors(t *testing.T) {
	publishErr := errors.New("publish failed")
	listenerErr := errors.New("listener failed")
	app := New(App{}, &subCaptureChannel{})
	app.Events().broker = failingPublisher{NewMemoryBroker(), publishErr}
	app.WS("created").Subscribe(testCreated, func(context.Context, NoInput) (NoOutput, NoErrors) { return NoOutput{}, nil })
	app.ON(testCreated).Command(func(context.Context, pubEvent) (NoOutput, NoErrors) { return NoOutput{}, listenerErr })
	requireBuild(t, app)
	err := testCreated.Dispatch(WithEvents(t.Context(), app.Events()), pubEvent{})
	if !errors.Is(err, listenerErr) || !errors.Is(err, publishErr) {
		t.Fatalf("missing dispatch error: %v", err)
	}
}

func TestStandalonePrivateEventSkipsEncoding(t *testing.T) {
	events, err := NewEvents(NewMemoryBroker())
	if err != nil {
		t.Fatal(err)
	}
	if err := Event[chan int]("internal").Dispatch(WithEvents(t.Context(), events), make(chan int)); err != nil {
		t.Fatalf("private payload was encoded: %v", err)
	}
}

func TestDispatchUsesInnermostApp(t *testing.T) {
	outer, inner := New(App{}), New(App{})
	var got []string
	outer.ON(testCreated).Command(func(context.Context, NoInput) (NoOutput, NoErrors) {
		got = append(got, "outer")
		return NoOutput{}, nil
	})
	inner.ON(testCreated).Command(func(ctx context.Context, in pubEvent) (NoOutput, NoErrors) {
		got = append(got, "inner")
		return NoOutput{}, testUpdated.Dispatch(ctx, "7", in)
	})
	inner.ON(testUpdated).Command(func(context.Context, NoInput) (NoOutput, NoErrors) {
		got = append(got, "nested")
		return NoOutput{}, nil
	})
	send := inner.Command(func(ctx context.Context, _ NoInput) (NoOutput, NoErrors) {
		child, cancel := context.WithCancel(ctx)
		defer cancel()
		return NoOutput{}, testCreated.Dispatch(child, pubEvent{})
	})
	run := outer.Command(func(ctx context.Context, _ NoInput) (NoOutput, NoErrors) {
		if _, err := send.Call(ctx, NoInput{}); err != nil {
			return NoOutput{}, err
		}
		return NoOutput{}, testCreated.Dispatch(ctx, pubEvent{})
	})
	requireBuild(t, inner)
	requireBuild(t, outer)
	ctx := WithEvents(t.Context(), inner.Events())
	if _, err := run.Call(ctx, NoInput{}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"inner", "nested", "outer"}) {
		t.Fatalf("dispatch order = %v", got)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := testCreated.Dispatch(cancelled, pubEvent{}); !errors.Is(err, context.Canceled) || len(got) != 3 {
		t.Fatalf("cancelled dispatch = %v, listeners = %v", err, got)
	}
}

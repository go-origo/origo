package core

import (
	"context"
	"errors"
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
	testCreated = Topic[pubEvent]("todo.created")
	testUpdated = KeyedTopic[pubEvent]("todo.updated")
)

func TestTopicAndKeyedTopicPublish(t *testing.T) {
	hub := NewMemoryBroker()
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

	if err := testCreated.Publish(t.Context(), hub, pubEvent{ID: 1, Name: "Milk", Span: 5 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if err := testUpdated.Publish(t.Context(), hub, "7", pubEvent{ID: 7, Name: "Eggs", Span: 2 * time.Minute}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotCreated), `"name":"Milk"`) || !strings.Contains(string(gotCreated), `"span":"5s"`) {
		t.Fatalf("created payload = %s", gotCreated)
	}
	if !strings.Contains(string(gotUpdated), `"id":7`) || !strings.Contains(string(gotUpdated), `"span":"2m0s"`) {
		t.Fatalf("updated payload = %s", gotUpdated)
	}

	if err := testCreated.Publish(t.Context(), nil, pubEvent{}); err == nil {
		t.Error("expected error for nil broker")
	}
	if err := testUpdated.Publish(t.Context(), hub, "", pubEvent{}); err == nil {
		t.Error("expected error for empty key")
	}
	if err := Topic[int]("bad/topic").Publish(t.Context(), hub, 1); err == nil {
		t.Error("expected error for slash in topic name")
	}
}

func TestMemoryBrokerUnsubscribeInsideDeliverAndRace(t *testing.T) {
	hub := NewMemoryBroker()
	var calls atomic.Int32
	var unsub func()
	var err error
	unsub, err = hub.Subscribe(t.Context(), "ev", func([]byte) {
		calls.Add(1)
		unsub() // must not deadlock
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = hub.Publish(t.Context(), "ev", []byte(`1`))
	_ = hub.Publish(t.Context(), "ev", []byte(`2`))
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}

	// Concurrent subscribe, publish, unsubscribe under -race.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				u, err := hub.Subscribe(t.Context(), "race", func([]byte) {})
				if err != nil {
					t.Error(err)
					return
				}
				_ = hub.Publish(t.Context(), "race", []byte(`{}`))
				u()
				u() // idempotent
			}
		})
	}
	wg.Wait()
}

type countingBroker struct {
	inner     *MemoryBroker
	subCalls  atomic.Int32
	unsubCnt  atomic.Int32
	failNext  atomic.Bool
	blockOnce chan struct{}
}

func (c *countingBroker) Publish(ctx context.Context, topic string, data []byte) error {
	return c.inner.Publish(ctx, topic, data)
}

func (c *countingBroker) Subscribe(ctx context.Context, topic string, deliver func([]byte)) (func(), error) {
	c.subCalls.Add(1)
	if c.blockOnce != nil {
		<-c.blockOnce
	}
	if c.failNext.Swap(false) {
		return nil, errors.New("remote down")
	}
	unsub, err := c.inner.Subscribe(ctx, topic, deliver)
	if err != nil {
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			c.unsubCnt.Add(1)
			unsub()
		})
	}, nil
}

func TestFanoutSharesOneRemoteSubscription(t *testing.T) {
	remote := &countingBroker{inner: NewMemoryBroker()}
	fan := Fanout(remote)

	var got1, got2 atomic.Int32
	u1, err := fan.Subscribe(t.Context(), "todo.created", func([]byte) { got1.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	u2, err := fan.Subscribe(t.Context(), "todo.created", func([]byte) { got2.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	if remote.subCalls.Load() != 1 {
		t.Fatalf("remote Subscribe calls = %d, want 1", remote.subCalls.Load())
	}

	if err := fan.Publish(t.Context(), "todo.created", []byte(`{"id":1}`)); err != nil {
		t.Fatal(err)
	}
	if got1.Load() != 1 || got2.Load() != 1 {
		t.Fatalf("delivered = (%d, %d), want (1, 1)", got1.Load(), got2.Load())
	}

	// Unsubscribing one keeps remote active.
	u1()
	if remote.unsubCnt.Load() != 0 {
		t.Fatalf("remote unsubscribed early: %d", remote.unsubCnt.Load())
	}
	_ = fan.Publish(t.Context(), "todo.created", []byte(`{"id":2}`))
	if got1.Load() != 1 || got2.Load() != 2 {
		t.Fatalf("after u1: (%d, %d), want (1, 2)", got1.Load(), got2.Load())
	}

	// Last unsubscribe cancels remote.
	u2()
	u2() // idempotent
	if remote.unsubCnt.Load() != 1 {
		t.Fatalf("remote unsub count = %d, want 1", remote.unsubCnt.Load())
	}

	// Remote failure does not poison future subscribes.
	remote.failNext.Store(true)
	if _, err := fan.Subscribe(t.Context(), "todo.created", func([]byte) {}); err == nil {
		t.Fatal("expected remote subscribe error")
	}
	u3, err := fan.Subscribe(t.Context(), "todo.created", func([]byte) { got1.Add(1) })
	if err != nil {
		t.Fatalf("resubscribe after failure = %v", err)
	}
	_ = fan.Publish(t.Context(), "todo.created", []byte(`{"id":3}`))
	if got1.Load() != 2 {
		t.Fatalf("got1 = %d, want 2", got1.Load())
	}
	u3()
}

func TestFanoutConcurrentSubscribers(t *testing.T) {
	gate := make(chan struct{})
	remote := &countingBroker{inner: NewMemoryBroker(), blockOnce: gate}
	fan := Fanout(remote)

	var wg sync.WaitGroup
	unsubs := make([]func(), 10)
	for i := range 10 {
		wg.Go(func() {
			u, err := fan.Subscribe(t.Context(), "shared", func([]byte) {})
			if err != nil {
				t.Error(err)
				return
			}
			unsubs[i] = u
		})
	}
	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()

	if remote.subCalls.Load() != 1 {
		t.Fatalf("concurrent remote Subscribe calls = %d, want 1", remote.subCalls.Load())
	}
	for _, u := range unsubs {
		if u != nil {
			u()
		}
	}
	if remote.unsubCnt.Load() != 1 {
		t.Fatalf("remote unsub count = %d, want 1", remote.unsubCnt.Load())
	}
}

func TestSubscribeBuildValidation(t *testing.T) {
	okUnkeyed := func(context.Context, NoInput) (NoOutput, NoErrors) { return NoOutput{}, nil }
	okKeyed := func(context.Context, NoInput) (string, NoErrors) { return "1", nil }

	tests := []struct {
		name string
		reg  func(*App)
		want string
	}{
		{"nil topic", func(a *App) { a.WS("x").Subscribe(nil, okUnkeyed) }, "topic is nil"},
		{"nil authorizer", func(a *App) {
			a.WS("x").Subscribe(testCreated, (func(context.Context, NoInput) (NoOutput, NoErrors))(nil))
		}, "authorizer is nil"},
		{"slash in topic", func(a *App) { a.WS("x").Subscribe(Topic[int]("a/b"), okUnkeyed) }, "invalid topic name"},
		{"dollar in topic", func(a *App) { a.WS("x").Subscribe(Topic[int]("$bad"), okUnkeyed) }, "invalid topic name"},
		{"unkeyed wrong return", func(a *App) { a.WS("x").Subscribe(testCreated, okKeyed) }, "returning core.NoOutput"},
		{"keyed wrong return", func(a *App) { a.WS("x").Subscribe(testUpdated, okUnkeyed) }, "returning string"},
		{"no ws address", func(a *App) { a.Subscribe(testCreated, okUnkeyed) }, "Subscribe requires WS"},
		{"http not supported", func(a *App) { a.HTTP("GET /x").WS("x").Subscribe(testCreated, okUnkeyed) }, "only supports WS, not HTTP"},
		{"duplicate ws sub", func(a *App) {
			a.WS("x").Subscribe(testCreated, okUnkeyed)
			a.WS("x").Subscribe(testCreated, okUnkeyed)
		}, "subscription is already used"},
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
	c.onAttach(b)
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
	// Cancel subscriber 1's context and unsubscribe it; subscriber 2 must still receive events.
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

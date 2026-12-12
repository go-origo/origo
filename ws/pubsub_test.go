package ws

import (
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
)

type pubTodo struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
}

type notAllowed struct {
	core.Forbidden[notAllowed]
}

var (
	todoCreatedEvent = core.Event[pubTodo]("todo.created")
	todoUpdatedEvent = core.KeyedEvent[pubTodo]("todo.updated")
	privateEvent     = core.Event[pubTodo]("internal.audit")
)

type trackedBroker struct {
	inner     *core.MemoryBroker
	active    atomic.Int32
	failSub   atomic.Bool
	unsubDone chan struct{}
}

func newTrackedBroker() *trackedBroker {
	return &trackedBroker{inner: core.NewMemoryBroker()}
}

func (b *trackedBroker) Publish(ctx context.Context, topic string, data []byte) error {
	return b.inner.Publish(ctx, topic, data)
}

func (b *trackedBroker) Subscribe(ctx context.Context, topic string, deliver func([]byte)) (func(), error) {
	if b.failSub.Load() {
		return nil, errors.New("broker down")
	}
	unsub, err := b.inner.Subscribe(ctx, topic, deliver)
	if err != nil {
		return nil, err
	}
	b.active.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			unsub()
			if b.active.Add(-1) == 0 && b.unsubDone != nil {
				select {
				case b.unsubDone <- struct{}{}:
				default:
				}
			}
		})
	}, nil
}

func TestBuildFailsWithoutBrokerAndRejectsNegativeLimits(t *testing.T) {
	t.Run("nil broker with subscribe", func(t *testing.T) {
		app := boot.New(core.App{}, New(Config{}))
		app.WS("todo.created").Subscribe(todoCreatedEvent, func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
		if err := app.Build(); err == nil || !strings.Contains(err.Error(), "Config.Broker") {
			t.Fatalf("Build = %v, want Config.Broker error", err)
		}
	})
	t.Run("negative MaxPending", func(t *testing.T) {
		app := boot.New(core.App{}, New(Config{MaxPending: -1}))
		if err := app.Build(); err == nil || !strings.Contains(err.Error(), "MaxPending") {
			t.Fatalf("Build = %v", err)
		}
	})
	t.Run("negative MaxSubscriptions", func(t *testing.T) {
		app := boot.New(core.App{}, New(Config{MaxSubscriptions: -1}))
		if err := app.Build(); err == nil || !strings.Contains(err.Error(), "MaxSubscriptions") {
			t.Fatalf("Build = %v", err)
		}
	})
}

func newPubSubServer(t *testing.T, hub core.Broker, cfg Config) (*httptest.Server, *Server, *core.Events) {
	t.Helper()
	events, err := core.NewEvents(hub)
	if err != nil {
		t.Fatal(err)
	}
	ch := New(cfg)
	app := boot.NewWithEvents(core.App{}, events, ch)
	app.Decorate("events", app.Events())
	app.Resolver("auth", func(_ context.Context, in struct {
		Token string `ws:"header=X-Token"`
	}) (string, core.Err[notAllowed]) {
		if in.Token == "" {
			return "", notAllowed{}
		}
		return in.Token, nil
	})
	app.WS("todo.create").Command(func(ctx context.Context, in struct {
		Title  string       `json:"title" validate:"required"`
		Events *core.Events `ext:"events"`
	}) (pubTodo, core.NoErrors) {
		td := pubTodo{ID: 7, Title: in.Title}
		_ = todoCreatedEvent.Dispatch(ctx, in.Events, td)
		_ = todoUpdatedEvent.Dispatch(ctx, in.Events, strconv.Itoa(td.ID), td)
		return td, nil
	})
	app.WS("todo.created").Doc(core.Doc{Summary: "New todos"}).Subscribe(todoCreatedEvent,
		func(_ context.Context, in struct {
			User string `ext:"auth"`
		}) (core.NoOutput, core.Err[notAllowed]) {
			if in.User == "banned" {
				return core.NoOutput{}, notAllowed{}
			}
			return core.NoOutput{}, nil
		})
	app.WS("todo.updated").Doc(core.Doc{Summary: "Todo updates"}).Subscribe(todoUpdatedEvent,
		func(_ context.Context, in struct {
			ID   int    `json:"id" validate:"min=1"`
			User string `ext:"auth"`
		}) (string, core.Err[notAllowed]) {
			if in.User != "ada" {
				return "", notAllowed{}
			}
			return strconv.Itoa(in.ID), nil
		})
	h, err := Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, ch, app.Events()
}

func TestPubSubUnkeyedKeyedTopicsAndUnsubscribe(t *testing.T) {
	hub := newTrackedBroker()
	srv, _, events := newPubSubServer(t, hub, Config{})

	c := dial(t, srv, http.Header{"X-Token": {"ada"}})

	// $topics discovery lists both topics with schemas.
	c.send(t, true, opText, []byte(`{"id":0,"method":"$topics"}`))
	_, rawTopics := c.read(t)
	var topicsResp struct {
		ID     int `json:"id"`
		Output []struct {
			Topic         string         `json:"topic"`
			Keyed         bool           `json:"keyed"`
			Summary       string         `json:"summary"`
			InputSchema   map[string]any `json:"inputSchema"`
			PayloadSchema map[string]any `json:"payloadSchema"`
		} `json:"output"`
	}
	if err := json.Unmarshal(rawTopics, &topicsResp); err != nil {
		t.Fatalf("unmarshal $topics = %v: %s", err, rawTopics)
	}
	if len(topicsResp.Output) != 2 || topicsResp.Output[0].Topic != "todo.created" || topicsResp.Output[0].Keyed ||
		topicsResp.Output[1].Topic != "todo.updated" || !topicsResp.Output[1].Keyed ||
		topicsResp.Output[1].PayloadSchema == nil {
		t.Fatalf("unexpected $topics: %+v", topicsResp.Output)
	}

	// Subscribe to unkeyed todo.created and keyed todo.updated (id=7).
	c.send(t, true, opText, []byte(`{"id":1,"method":"$subscribe","input":{"topic":"todo.created"}}`))
	_, ack1 := c.read(t)
	if string(ack1) != `{"id":1,"output":{"topic":"todo.created"}}` {
		t.Fatalf("ack1 = %s", ack1)
	}

	c.send(t, true, opText, []byte(`{"id":2,"method":"$subscribe","input":{"topic":"todo.updated","input":{"id":7}}}`))
	_, ack2 := c.read(t)
	if string(ack2) != `{"id":2,"output":{"topic":"todo.updated","key":"7"}}` {
		t.Fatalf("ack2 = %s", ack2)
	}

	// Dispatch to a different key (8) -> must not be delivered.
	if err := todoUpdatedEvent.Dispatch(t.Context(), events, "8", pubTodo{ID: 8, Title: "Other"}); err != nil {
		t.Fatal(err)
	}
	if err := todoCreatedEvent.Dispatch(t.Context(), events, pubTodo{ID: 7, Title: "Milk"}); err != nil {
		t.Fatal(err)
	}
	if err := todoUpdatedEvent.Dispatch(t.Context(), events, "7", pubTodo{ID: 7, Title: "Milk"}); err != nil {
		t.Fatal(err)
	}

	_, push1 := c.read(t)
	_, push2 := c.read(t)
	if string(push1) != `{"topic":"todo.created","data":{"id":7,"title":"Milk"}}` {
		t.Fatalf("push1 = %s", push1)
	}
	if string(push2) != `{"topic":"todo.updated","key":"7","data":{"id":7,"title":"Milk"}}` {
		t.Fatalf("push2 = %s", push2)
	}

	// Unsubscribe from todo.updated/7 and verify no more pushes arrive for it.
	c.send(t, true, opText, []byte(`{"id":3,"method":"$unsubscribe","input":{"topic":"todo.updated","key":"7"}}`))
	_, unAck := c.read(t)
	if string(unAck) != `{"id":3,"output":{"topic":"todo.updated","key":"7"}}` {
		t.Fatalf("unAck = %s", unAck)
	}
	if hub.active.Load() != 1 {
		t.Fatalf("active subs = %d, want 1", hub.active.Load())
	}

	_ = todoUpdatedEvent.Dispatch(t.Context(), events, "7", pubTodo{ID: 7, Title: "AfterUnsub"})
	_ = todoCreatedEvent.Dispatch(t.Context(), events, pubTodo{ID: 9, Title: "StillSubscribed"})
	_, push3 := c.read(t)
	if string(push3) != `{"topic":"todo.created","data":{"id":9,"title":"StillSubscribed"}}` {
		t.Fatalf("push3 = %s, want only todo.created", push3)
	}
}

func TestPubSubAuthValidationLimitsAndBrokerErrors(t *testing.T) {
	hub := newTrackedBroker()
	srv, _, _ := newPubSubServer(t, hub, Config{MaxSubscriptions: 1, DisableMethods: true})

	// Unauthenticated connection rejected by authorizer.
	anon := dial(t, srv, nil)
	anon.send(t, true, opText, []byte(`{"id":1,"method":"$subscribe","input":{"topic":"todo.created"}}`))
	_, resp := anon.read(t)
	if !strings.Contains(string(resp), `"category":"forbidden"`) || !strings.Contains(string(resp), `"code":"not_allowed"`) {
		t.Fatalf("anon subscribe = %s", resp)
	}

	// $topics disabled when DisableMethods is true.
	anon.send(t, true, opText, []byte(`{"id":2,"method":"$topics"}`))
	_, resp = anon.read(t)
	if !strings.Contains(string(resp), `"code":"unknown_method"`) {
		t.Fatalf("$topics when DisableMethods = %s", resp)
	}

	// Unknown topic returns unknown_topic.
	ada := dial(t, srv, http.Header{"X-Token": {"ada"}})
	ada.send(t, true, opText, []byte(`{"id":3,"method":"$subscribe","input":{"topic":"nope"}}`))
	_, resp = ada.read(t)
	if !strings.Contains(string(resp), `"code":"unknown_topic"`) {
		t.Fatalf("unknown topic = %s", resp)
	}

	// Validation error on keyed topic input.
	ada.send(t, true, opText, []byte(`{"id":4,"method":"$subscribe","input":{"topic":"todo.updated","input":{"id":0}}}`))
	_, resp = ada.read(t)
	if !strings.Contains(string(resp), `"category":"invalid"`) || !strings.Contains(string(resp), `"field":"id"`) {
		t.Fatalf("invalid input = %s", resp)
	}

	// Broker failure returns unavailable.
	hub.failSub.Store(true)
	ada.send(t, true, opText, []byte(`{"id":5,"method":"$subscribe","input":{"topic":"todo.created"}}`))
	_, resp = ada.read(t)
	if !strings.Contains(string(resp), `"category":"unavailable"`) || !strings.Contains(string(resp), `"code":"broker_unavailable"`) {
		t.Fatalf("broker down = %s", resp)
	}
	hub.failSub.Store(false)

	// MaxSubscriptions = 1: first succeeds, idempotent duplicate succeeds, second distinct fails with limited.
	ada.send(t, true, opText, []byte(`{"id":6,"method":"$subscribe","input":{"topic":"todo.created"}}`))
	_, resp = ada.read(t)
	if !strings.Contains(string(resp), `"output":{"topic":"todo.created"}`) {
		t.Fatalf("first sub = %s", resp)
	}
	ada.send(t, true, opText, []byte(`{"id":7,"method":"$subscribe","input":{"topic":"todo.created"}}`))
	_, resp = ada.read(t)
	if !strings.Contains(string(resp), `"output":{"topic":"todo.created"}`) {
		t.Fatalf("idempotent re-sub = %s", resp)
	}
	ada.send(t, true, opText, []byte(`{"id":8,"method":"$subscribe","input":{"topic":"todo.updated","input":{"id":1}}}`))
	_, resp = ada.read(t)
	if !strings.Contains(string(resp), `"category":"limited"`) || !strings.Contains(string(resp), `"code":"too_many_subscriptions"`) {
		t.Fatalf("over limit = %s", resp)
	}
}

func TestPubSubSlowConsumerClosesWith1013(t *testing.T) {
	hub := newTrackedBroker()
	hub.unsubDone = make(chan struct{}, 1)
	srv, _, events := newPubSubServer(t, hub, Config{MaxPending: 2, IdleTimeout: NoTimeout})

	c := dial(t, srv, http.Header{"X-Token": {"ada"}})
	c.send(t, true, opText, []byte(`{"id":1,"method":"$subscribe","input":{"topic":"todo.created"}}`))
	_, ack := c.read(t)
	if !strings.Contains(string(ack), `"topic":"todo.created"`) {
		t.Fatalf("ack = %s", ack)
	}

	// Dispatch a large burst without reading so the bounded MaxPending=2 queue overflows.
	big := pubTodo{ID: 1, Title: strings.Repeat("x", 32*1024)}
	for i := range 200 {
		big.ID = i
		_ = todoCreatedEvent.Dispatch(t.Context(), events, big)
	}

	// Drain until the server sends the 1013 close frame.
	var gotCloseCode uint16
	var gotReason string
	for {
		op, payload := c.read(t)
		if op == opClose {
			if len(payload) >= 2 {
				gotCloseCode = binary.BigEndian.Uint16(payload[:2])
				gotReason = string(payload[2:])
			}
			break
		}
	}
	if gotCloseCode != closeTryAgainLater || gotReason != "slow consumer" {
		t.Fatalf("close = (%d, %q), want (1013, %q)", gotCloseCode, gotReason, "slow consumer")
	}

	select {
	case <-hub.unsubDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("subscriptions were not cleaned up; active = %d", hub.active.Load())
	}
}

func TestPubSubCleanupOnDisconnectAndDrain(t *testing.T) {
	t.Run("disconnect cleans up", func(t *testing.T) {
		hub := newTrackedBroker()
		hub.unsubDone = make(chan struct{}, 1)
		srv, _, _ := newPubSubServer(t, hub, Config{})

		c := dial(t, srv, http.Header{"X-Token": {"ada"}})
		c.send(t, true, opText, []byte(`{"id":1,"method":"$subscribe","input":{"topic":"todo.created"}}`))
		_, _ = c.read(t)
		if hub.active.Load() != 1 {
			t.Fatalf("active = %d, want 1", hub.active.Load())
		}
		_ = c.nc.Close()
		select {
		case <-hub.unsubDone:
		case <-time.After(2 * time.Second):
			t.Fatalf("disconnect did not unsubscribe; active = %d", hub.active.Load())
		}
	})

	t.Run("shutdown drain cleans up", func(t *testing.T) {
		hub := newTrackedBroker()
		hub.unsubDone = make(chan struct{}, 1)
		srv, wsSrv, _ := newPubSubServer(t, hub, Config{})

		c := dial(t, srv, http.Header{"X-Token": {"ada"}})
		c.send(t, true, opText, []byte(`{"id":1,"method":"$subscribe","input":{"topic":"todo.created"}}`))
		_, _ = c.read(t)
		wsSrv.DrainHTTP(channel.Key{})
		op, payload := c.read(t)
		if op != opClose || len(payload) < 2 || binary.BigEndian.Uint16(payload[:2]) != closeGoingAway {
			t.Fatalf("drain frame = (op=%d, payload=%q), want 1001", op, payload)
		}
		select {
		case <-hub.unsubDone:
		case <-time.After(2 * time.Second):
			t.Fatalf("drain did not unsubscribe; active = %d", hub.active.Load())
		}
	})
}

func TestPubSubMultiClientRace(t *testing.T) {
	hub := core.NewMemoryBroker()
	srv, _, events := newPubSubServer(t, hub, Config{MaxPending: 128})

	var wg sync.WaitGroup
	for i := range 6 {
		wg.Go(func() {
			c := dial(t, srv, http.Header{"X-Token": {"ada"}})
			c.send(t, true, opText, []byte(`{"id":1,"method":"$subscribe","input":{"topic":"todo.created"}}`))
			_, _ = c.read(t)
			for j := range 5 {
				_ = todoCreatedEvent.Dispatch(t.Context(), events, pubTodo{ID: i*10 + j, Title: "race"})
			}
			for range 5 {
				_, _ = c.read(t)
			}
			c.send(t, true, opText, []byte(`{"id":2,"method":"$unsubscribe","input":{"topic":"todo.created"}}`))
			_ = c.nc.Close()
		})
	}
	wg.Wait()
}

func TestPubSubDisableMethodsAndKeyedUnsubscribeValidation(t *testing.T) {
	hub := core.NewMemoryBroker()
	srv, _, _ := newPubSubServer(t, hub, Config{DisableMethods: true})
	c := dial(t, srv, http.Header{"X-Token": {"ada"}})

	c.send(t, true, opText, []byte(`{"id":1,"method":"$topics"}`))
	_, raw := c.read(t)
	if !strings.Contains(string(raw), `"code":"unknown_method"`) {
		t.Fatalf("$topics with DisableMethods = %s", raw)
	}

	c.send(t, true, opText, []byte(`{"id":2,"method":"$unsubscribe","input":{"topic":"todo.updated"}}`))
	_, raw = c.read(t)
	if !strings.Contains(string(raw), `"code":"bad_request"`) {
		t.Fatalf("keyed $unsubscribe without key = %s", raw)
	}
}

func TestPubSubBackendListenerAndClientPushPrivateByDefault(t *testing.T) {
	hub := core.NewMemoryBroker()
	events, err := core.NewEvents(hub)
	if err != nil {
		t.Fatal(err)
	}
	unsub, err := hub.Subscribe(t.Context(), privateEvent.Name(), func([]byte) { t.Error("private event reached broker") })
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()
	app := boot.NewWithEvents(core.App{}, events, New(Config{}))
	app.Decorate("events", app.Events())

	var gotCreated, gotPrivate atomic.Int32
	app.On(todoCreatedEvent).Command(func(_ context.Context, td pubTodo) (core.NoOutput, core.NoErrors) {
		if td.Title == "From command" {
			gotCreated.Add(1)
		}
		return core.NoOutput{}, nil
	})
	app.On(privateEvent).Command(func(_ context.Context, _ pubTodo) (core.NoOutput, core.NoErrors) {
		gotPrivate.Add(1)
		return core.NoOutput{}, nil
	})

	type createIn struct {
		Events *core.Events `ext:"events"`
		Title  string       `json:"title" validate:"required"`
	}
	createCmd := app.Command(func(ctx context.Context, in createIn) (pubTodo, core.NoErrors) {
		todo := pubTodo{ID: 42, Title: in.Title}
		_ = todoCreatedEvent.Dispatch(ctx, in.Events, todo)
		_ = privateEvent.Dispatch(ctx, in.Events, todo)
		return todo, nil
	})
	// Only todoCreatedEvent is exposed on WS; privateEvent stays backend-only.
	app.WS("todo.created").Subscribe(todoCreatedEvent, func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	})
	h, err := Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	c := dial(t, srv, nil)

	// Private backend event is rejected on WS subscribe.
	c.send(t, true, opText, []byte(`{"id":0,"method":"$subscribe","input":{"topic":"internal.audit"}}`))
	_, denied := c.read(t)
	if !strings.Contains(string(denied), `"code":"unknown_topic"`) {
		t.Fatalf("private event subscribe = %s, want unknown_topic", denied)
	}

	c.send(t, true, opText, []byte(`{"id":1,"method":"$subscribe","input":{"topic":"todo.created"}}`))
	_, _ = c.read(t)

	if _, err := createCmd.Call(t.Context(), createIn{Title: "From command"}); err != nil {
		t.Fatal(err)
	}
	_, push := c.read(t)
	if !strings.Contains(string(push), `"topic":"todo.created"`) || !strings.Contains(string(push), `"title":"From command"`) {
		t.Fatalf("push = %s", push)
	}
	if gotCreated.Load() != 1 || gotPrivate.Load() != 1 {
		t.Fatalf("backend listeners: created=%d private=%d, want 1, 1", gotCreated.Load(), gotPrivate.Load())
	}
}

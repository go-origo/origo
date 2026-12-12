package core

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/go-origo/origo/internal/channel"
)

// Broker delivers encoded events to subscribers on the exact topic named by
// the publisher. Implementations must support concurrent use. Ordering, retries
// and durability depend on the implementation.
type Broker interface {
	// Publish borrows data until it returns. A broker that retains data must
	// copy it. A nil error means the broker accepted the event, even if there
	// were no subscribers.
	Publish(ctx context.Context, topic string, data []byte) error

	// Subscribe registers a non-nil callback. Setup should stop promptly when
	// ctx is canceled. On success the caller must call unsubscribe, even if
	// ctx is later canceled. On failure the broker must release any resources
	// acquired during setup.
	//
	// Calls to deliver may overlap and may begin before Subscribe returns.
	// Treat the payload as read-only and copy it to keep it beyond the call.
	// Unsubscribe must be safe to call concurrently and repeatedly. Deliveries
	// already in progress may finish after unsubscribe returns.
	Subscribe(ctx context.Context, topic string, deliver func([]byte)) (unsubscribe func(), err error)
}

// EventSpec describes a declared Event[T] or KeyedEvent[T]. Only core defines
// implementations.
type EventSpec interface {
	eventMeta() (name string, keyed bool, payload reflect.Type)
}

// Event is a typed domain event with payload T. Dispatch runs registered
// in-process On listeners and, for events enabled for broadcast, sends the
// JSON-encoded payload to subscribed clients.
type Event[T any] string

// Name returns the event name.
func (e Event[T]) Name() string { return string(e) }

func (e Event[T]) eventMeta() (string, bool, reflect.Type) {
	return string(e), false, reflect.TypeFor[T]()
}

// Dispatch invokes every in-process On listener for e and broadcasts only
// if enabled. See Events for error handling.
func (e Event[T]) Dispatch(ctx context.Context, events *Events, payload T) error {
	if events == nil {
		return errors.New("origo: event dispatcher is nil")
	}
	name := string(e)
	if !validEventName(name) {
		return fmt.Errorf("origo: invalid event name %q", name)
	}
	return events.dispatch(ctx, name, "", reflect.TypeFor[T](), payload)
}

// KeyedEvent is a typed domain event scoped by a string key (for example a
// record or room ID). Dispatch runs registered in-process On listeners and,
// when enabled for broadcast, publishes to "<name>/<key>".
type KeyedEvent[T any] string

// Name returns the base event name.
func (e KeyedEvent[T]) Name() string { return string(e) }

func (e KeyedEvent[T]) eventMeta() (string, bool, reflect.Type) {
	return string(e), true, reflect.TypeFor[T]()
}

// Dispatch invokes every in-process On listener for e and publishes payload to
// the attached Broker under "<name>/<key>" if enabled. See Events for error handling.
func (e KeyedEvent[T]) Dispatch(ctx context.Context, events *Events, key string, payload T) error {
	if events == nil {
		return errors.New("origo: event dispatcher is nil")
	}
	name := string(e)
	if !validEventName(name) {
		return fmt.Errorf("origo: invalid event name %q", name)
	}
	if key == "" {
		return fmt.Errorf("origo: keyed event %q requires a non-empty key", name)
	}
	return events.dispatch(ctx, name, key, reflect.TypeFor[T](), payload)
}

func validEventName(name string) bool {
	if name == "" || strings.HasPrefix(name, "$") {
		return false
	}
	return !strings.ContainsAny(name, "/ \t\r\n")
}

type eventDefinition struct {
	payload   reflect.Type
	keyed     bool
	broadcast bool
	at        string
}

// Events runs listeners in registration order, then publishes enabled events.
// Listener failures do not skip later listeners or prevent publication. Dispatch
// joins listener, encoding and broker errors. Retrying may repeat side effects.
type Events struct {
	s           *shared
	definitions map[string]eventDefinition
	listeners   map[string][]func(context.Context, any) error
	broker      Broker
}

type pendingListener struct {
	events []EventSpec
	info   *Info
	bind   func(ev EventSpec) (func(context.Context, any) error, error)
}

// NewEvents creates a standalone dispatcher. Only the listed events may
// leave the process. Use app.Events() for an application's own dispatcher.
func NewEvents(broker Broker, broadcast ...EventSpec) (*Events, error) {
	if broker != nil && isNil(broker) {
		return nil, errors.New("invalid Broker: typed nil")
	}
	if len(broadcast) != 0 && broker == nil {
		return nil, errors.New("cannot enable Broadcast without a Broker")
	}
	e := &Events{broker: broker}
	for i, ev := range broadcast {
		if isNil(ev) {
			return nil, fmt.Errorf("invalid Broadcast[%d]: nil event", i)
		}
		name, keyed, payload := ev.eventMeta()
		if !validEventName(name) {
			return nil, fmt.Errorf("invalid event name %q in Broadcast[%d]", name, i)
		}
		if err := e.register(name, keyed, payload, true, fmt.Sprintf("Broadcast[%d]", i)); err != nil {
			return nil, err
		}
	}
	return e, nil
}

func (e *Events) register(name string, keyed bool, payload reflect.Type, broadcast bool, at string) error {
	if e.definitions == nil {
		e.definitions = make(map[string]eventDefinition)
	}
	prev, ok := e.definitions[name]
	if ok && (prev.keyed != keyed || prev.payload != payload) {
		return fmt.Errorf("%s: event %q conflicts with declaration at %s", at, name, prev.at)
	}
	e.definitions[name] = eventDefinition{payload: payload, keyed: keyed, broadcast: broadcast || prev.broadcast, at: at}
	return nil
}

func (e *Events) dispatch(ctx context.Context, name, key string, payloadType reflect.Type, payload any) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if e.s != nil {
		if !e.s.done.Load() {
			return errors.New("origo: Dispatch needs Build first")
		}
		if err := e.s.buildErr; err != nil {
			return err
		}
	}

	def, ok := e.definitions[name]
	if !ok {
		return nil
	}
	if def.payload != payloadType || def.keyed != (key != "") {
		return fmt.Errorf("origo: event %q conflicts with declaration at %s", name, def.at)
	}
	var errs []error
	for _, run := range e.listeners[name] {
		if err := run(ctx, payload); err != nil {
			errs = append(errs, err)
		}
	}

	if def.broadcast && e.broker != nil {
		data, err := channel.MarshalJSON(payload)
		if err != nil {
			errs = append(errs, fmt.Errorf("origo: encode event %q: %w", name, err))
		} else {
			topic := name
			if key != "" {
				topic = name + "/" + key
			}
			if err := e.broker.Publish(ctx, topic, data); err != nil {
				errs = append(errs, err)
			}
		}
	}

	return errors.Join(errs...)
}

// Events returns the app's Events dispatcher, wired during Build to every On
// listener and to the application broker.
func (e *Ext[S]) Events() *Events {
	if e == nil || e.n == nil {
		return nil
	}
	return e.n.shared.events
}

// On attaches the chain to a domain event so its Command runs as an in-process
// listener whenever the event is dispatched.
func (e *Ext[S]) On(event EventSpec) *S {
	x := e.open()
	if isNil(event) {
		x.n.fail("the event is nil")
		return x.self
	}
	name, _, _ := event.eventMeta()
	if !validEventName(name) {
		x.n.fail("invalid event name %q: must be non-empty, contain no '/' or whitespace, and not start with '$'", name)
		return x.self
	}
	x.n.events = append(x.n.events, event)
	return x.self
}

func (n *node) allEvents() []EventSpec {
	var out []EventSpec
	for _, a := range n.above() {
		out = append(out, a.events...)
	}
	return out
}

// Subscription describes a client-facing event subscription registered via
// Ext.Subscribe. Channels inspect Built.Subscriptions during Attach.
type Subscription struct {
	Event      string
	Keyed      bool
	Payload    reflect.Type
	Authorizer *Info
}

// Subscribe closes the chain with a WebSocket client subscription to event
// authorized by f. Only declared subscriptions accept WebSocket clients.
//
// For an unkeyed Event[T], f must return (core.NoOutput, Result[L]).
// For a KeyedEvent[T], f must return (string, Result[L]); the returned non-empty
// key selects the subscription scope "<event>/<key>".
//
// Subscribe runs f through the full origo pipeline (resolvers, middleware,
// validation, handshake headers/cookies, and OnBuild hooks).
func (e *Ext[S]) Subscribe[I, O any, L failures](event EventSpec, f func(context.Context, I) (O, Result[L])) {
	var l L
	n := e.open().n
	if n.closed {
		return
	}
	n.closed = true
	if len(n.allEvents()) > 0 {
		n.fail("Subscribe cannot be combined with On")
		return
	}
	if isNil(event) {
		n.fail("the event is nil")
		return
	}
	if f == nil {
		n.fail("the subscribe authorizer is nil")
		return
	}
	eventName, keyed, payloadT := event.eventMeta()
	if !validEventName(eventName) {
		n.fail("invalid event name %q: must be non-empty, contain no '/' or whitespace, and not start with '$'", eventName)
		return
	}

	outT := reflect.TypeFor[O]()
	if keyed {
		if outT != reflect.TypeFor[string]() {
			n.fail("keyed event %q requires an authorizer returning string, got %v", eventName, outT)
			return
		}
	} else {
		if outT != reflect.TypeFor[NoOutput]() {
			n.fail("unkeyed event %q requires an authorizer returning core.NoOutput, got %v", eventName, outT)
			return
		}
	}

	for _, ch := range []string{"http", "cli", "mcp", "cron", "grpc"} {
		if _, ok := n.address[ch]; ok {
			n.fail("Subscribe only supports WS, not %s", strings.ToUpper(ch))
		}
	}
	if wsAddr, ok := n.address["ws"]; !ok || wsAddr == "" {
		n.fail("Subscribe requires WS")
	} else if !matchAddress("ws", wsAddr) {
		n.fail("WS(%q) isn't an address such as %s", wsAddr, `"todo.created"`)
	}

	info := &Info{
		At:     n.caller(),
		Doc:    n.doc,
		In:     reflect.TypeFor[I](),
		Out:    outT,
		n:      n,
		s:      n.shared,
		failed: l.list(),
	}
	info.execAny, info.execAnyPtr, info.runAny = makeSubscriptionRunners(info, f)

	sub := &Subscription{
		Event:      eventName,
		Keyed:      keyed,
		Payload:    payloadT,
		Authorizer: info,
	}
	n.subs = append(n.subs, sub)
}

func makeSubscriptionRunners[I, O any, L failures](
	info *Info,
	f func(context.Context, I) (O, Result[L]),
) (
	execAny func(context.Context, source, *call) (any, error),
	execAnyPtr func(context.Context, source, *call) (any, error),
	runAny func(*runCtx, source, *View) (any, error),
) {
	var execute func(context.Context, source, *call) (O, error)
	if reflect.TypeFor[I]() == noInputT {
		execute = func(ctx context.Context, src source, _ *call) (O, error) {
			var in I
			var zero O
			if check := src.req.CheckEmpty; check != nil {
				if err := check(); err != nil {
					return zero, err
				}
			}
			// The local assignment preserves the interface identity on Go 1.27.4.
			out, failed := f(ctx, in)
			return out, failed
		}
	} else {
		execute = func(ctx context.Context, src source, c *call) (O, error) {
			var in I
			var zero O
			if info.input != nil && !info.input.isEmpty {
				if err := fillInput(ctx, src, c, &in, info.input); err != nil {
					return zero, err
				}
			}
			if check := src.req.CheckEmpty; check != nil && (info.input == nil || !info.input.channel(src.channel).hasNormal) {
				if err := check(); err != nil {
					return zero, err
				}
			}
			// The local assignment preserves the interface identity on Go 1.27.4.
			out, failed := f(ctx, in)
			return out, failed
		}
	}

	execAny = func(ctx context.Context, src source, c *call) (any, error) {
		out, err := execute(ctx, src, c)
		if err != nil {
			return nil, err
		}
		return out, nil
	}
	execAnyPtr = func(ctx context.Context, src source, c *call) (any, error) {
		out, err := execute(ctx, src, c)
		if err != nil {
			return nil, err
		}
		return &out, nil
	}
	runAny = func(rc *runCtx, src source, v *View) (any, error) {
		return runAnyWith(rc, src, v, execAny)
	}
	return execAny, execAnyPtr, runAny
}

func (s *shared) validateEvents() error {
	var errs []error
	for _, sub := range s.subs {
		if err := s.events.register(sub.Event, sub.Keyed, sub.Payload, true, sub.Authorizer.At); err != nil {
			errs = append(errs, err)
		}
	}

	if len(s.listeners) > 0 && s.events.listeners == nil {
		s.events.listeners = make(map[string][]func(context.Context, any) error)
	}
	for _, pl := range s.listeners {
		perCmd := make(map[string]bool, len(pl.events))
		for _, ev := range pl.events {
			name, keyed, payload := ev.eventMeta()
			if perCmd[name] {
				errs = append(errs, fmt.Errorf("%s: duplicate On(%q) on the same command", pl.info.At, name))
				continue
			}
			perCmd[name] = true
			pl.info.eventNames = append(pl.info.eventNames, name)
			if err := s.events.register(name, keyed, payload, false, pl.info.At); err != nil {
				errs = append(errs, err)
				continue
			}
			run, err := pl.bind(ev)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", pl.info.At, err))
				continue
			}
			s.events.listeners[name] = append(s.events.listeners[name], run)
		}
	}

	return errors.Join(errs...)
}

func bindEventListener[I, O any](cmd *Command[I, O], ev EventSpec) (func(context.Context, any) error, error) {
	name, _, payloadT := ev.eventMeta()
	if outT := reflect.TypeFor[O](); outT != reflect.TypeFor[NoOutput]() {
		return nil, fmt.Errorf("event listener for %q must return core.NoOutput, got %v", name, outT)
	}

	inT := reflect.TypeFor[I]()
	if inT == payloadT {
		return func(ctx context.Context, payload any) error {
			_, err := cmd.Call(ctx, payload.(I))
			return err
		}, nil
	}

	if inT == noInputT || (cmd.info.input != nil && cmd.info.input.onlyExt) {
		return func(ctx context.Context, _ any) error {
			var in I
			_, err := cmd.Call(ctx, in)
			return err
		}, nil
	}

	if inT.Kind() == reflect.Struct {
		embedIdx, ok := findEmbeddedPayloadField(inT, payloadT)
		if ok {
			return func(ctx context.Context, payload any) error {
				var in I
				dst := reflect.ValueOf(&in).Elem().FieldByIndex(embedIdx)
				src := reflect.ValueOf(payload)
				if dst.CanSet() {
					dst.Set(src)
				} else {
					for i := range payloadT.NumField() {
						if f := dst.Field(i); f.CanSet() {
							f.Set(src.Field(i))
						}
					}
				}
				_, err := cmd.Call(ctx, in)
				return err
			}, nil
		}
	}

	return nil, fmt.Errorf("event %q carries %v, which does not match listener input %v", name, payloadT, inT)
}

// findEmbeddedPayloadField looks for an anonymous embedded field of type
// payloadT inside struct inT and ensures every other input field is an ext
// dependency (so Dispatch supplies all non-ext data).
func findEmbeddedPayloadField(inT, payloadT reflect.Type) ([]int, bool) {
	var embedIdx []int
	for i := range inT.NumField() {
		sf := inT.Field(i)
		if sf.Anonymous && sf.Type == payloadT {
			if embedIdx != nil {
				return nil, false
			}
			embedIdx = sf.Index
		}
	}
	if embedIdx == nil {
		return nil, false
	}
	it := inputInfo(inT)
	if it.err != nil {
		return nil, false
	}
	for _, f := range it.fields {
		if f.isExt {
			continue
		}
		if len(f.index) == 0 || f.index[0] != embedIdx[0] {
			return nil, false
		}
	}
	return embedIdx, true
}

// MemoryBroker is an in-process Broker using a copy-on-write subscriber table.
// Publish calls subscribers synchronously in registration order without holding
// a lock. A callback can unsubscribe itself. Concurrent publishes can overlap.
type MemoryBroker struct {
	mu    sync.Mutex
	table atomic.Pointer[map[string][]*memSub]
}

type memSub struct {
	deliver func([]byte)
	active  atomic.Bool
}

// NewMemoryBroker returns a new in-process Broker.
func NewMemoryBroker() *MemoryBroker {
	return &MemoryBroker{}
}

// Publish delivers data to every current subscriber of topic without taking a lock.
func (b *MemoryBroker) Publish(ctx context.Context, topic string, data []byte) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	m := b.table.Load()
	if m == nil {
		return nil
	}
	subs := (*m)[topic]
	for _, sub := range subs {
		if sub.active.Load() {
			sub.deliver(data)
		}
	}
	return nil
}

// Subscribe checks ctx on entry. The subscription lasts until the caller
// invokes the returned unsubscribe function.
func (b *MemoryBroker) Subscribe(ctx context.Context, topic string, deliver func([]byte)) (func(), error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if deliver == nil {
		return nil, errors.New("origo: deliver callback is nil")
	}
	return b.subscribe(topic, deliver), nil
}

func (b *MemoryBroker) subscribe(topic string, deliver func([]byte)) func() {
	sub := &memSub{deliver: deliver}
	sub.active.Store(true)

	b.mu.Lock()
	next := cloneSubMap(b.table.Load())
	next[topic] = append(slices.Clone(next[topic]), sub)
	b.table.Store(&next)
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			sub.active.Store(false)
			b.mu.Lock()
			cur := cloneSubMap(b.table.Load())
			list := cur[topic]
			if idx := slices.Index(list, sub); idx >= 0 {
				updated := slices.Delete(slices.Clone(list), idx, idx+1)
				if len(updated) == 0 {
					delete(cur, topic)
				} else {
					cur[topic] = updated
				}
				b.table.Store(&cur)
			}
			b.mu.Unlock()
		})
	}
}

func cloneSubMap(cur *map[string][]*memSub) map[string][]*memSub {
	if cur == nil || len(*cur) == 0 {
		return make(map[string][]*memSub)
	}
	return maps.Clone(*cur)
}

type fanoutBroker struct {
	remote Broker
	mu     sync.Mutex
	topics map[string]*fanoutTopic
}

type fanoutTopic struct {
	local       MemoryBroker
	cancel      context.CancelFunc
	refs        int
	ready       chan struct{}
	err         error
	remoteUnsub func()
}

// Fanout wraps a remote Broker so that multiple local subscribers to the same
// topic share one remote subscription per wrapper. Publish delegates to remote.
// A nil remote selects a standalone [MemoryBroker].
// Each caller can cancel its wait during setup. The remote context is canceled
// when the last waiter leaves or the last active subscriber unsubscribes.
// After Subscribe succeeds, callers must use the returned function to unsubscribe.
func Fanout(remote Broker) Broker {
	if remote == nil {
		return NewMemoryBroker()
	}
	return &fanoutBroker{
		remote: remote,
		topics: make(map[string]*fanoutTopic),
	}
}

func (f *fanoutBroker) Publish(ctx context.Context, topic string, data []byte) error {
	return f.remote.Publish(ctx, topic, data)
}

func (f *fanoutBroker) Subscribe(ctx context.Context, topic string, deliver func([]byte)) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if deliver == nil {
		return nil, errors.New("origo: deliver callback is nil")
	}

	f.mu.Lock()
	ft := f.topics[topic]
	first := ft == nil
	if first {
		ft = &fanoutTopic{ready: make(chan struct{})}
		f.topics[topic] = ft
	}
	ft.refs++
	f.mu.Unlock()

	// Install the first callback before the remote can deliver during setup.
	localUnsub := ft.local.subscribe(topic, deliver)
	if first {
		setup, cancel := context.WithCancel(context.WithoutCancel(ctx))
		ft.cancel = cancel
		go f.connect(setup, topic, ft)
	}
	select {
	case <-ft.ready:
	case <-ctx.Done():
	}
	err := ctx.Err()
	if err == nil {
		err = ft.err
	}
	if err != nil {
		localUnsub()
		f.releaseRef(topic, ft)
		return nil, err
	}
	return f.makeUnsub(topic, ft, localUnsub), nil
}

func (f *fanoutBroker) connect(ctx context.Context, topic string, ft *fanoutTopic) {
	unsub, err := f.remote.Subscribe(ctx, topic, func(data []byte) {
		_ = ft.local.Publish(ctx, topic, data)
	})
	f.mu.Lock()
	ft.err = err
	// A retry can already own this name when an abandoned setup completes.
	if f.topics[topic] == ft {
		if err != nil {
			delete(f.topics, topic)
		} else {
			ft.remoteUnsub = unsub
			unsub = nil
		}
	}
	close(ft.ready)
	f.mu.Unlock()
	if err != nil {
		ft.cancel()
	} else if unsub != nil {
		unsub()
	}
}

func (f *fanoutBroker) makeUnsub(topic string, ft *fanoutTopic, localUnsub func()) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			localUnsub()
			f.releaseRef(topic, ft)
		})
	}
}

func (f *fanoutBroker) releaseRef(topic string, ft *fanoutTopic) {
	f.mu.Lock()
	ft.refs--
	if ft.refs != 0 || f.topics[topic] != ft {
		f.mu.Unlock()
		return
	}
	delete(f.topics, topic)
	unsub := ft.remoteUnsub
	f.mu.Unlock()
	ft.cancel()
	if unsub != nil {
		unsub()
	}
}

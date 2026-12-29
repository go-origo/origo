package core

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/commit"
)

// EventSpec describes a declared Event[T] or KeyedEvent[T]. Only core defines
// implementations.
type EventSpec interface {
	eventMeta() (name string, keyed bool, payload reflect.Type)
}

// Event is a typed domain event with payload T. Dispatch runs registered
// in-process ON listeners and, for events enabled for broadcast, sends the
// JSON-encoded payload to subscribed clients.
type Event[T any] string

// Name returns the event name.
func (e Event[T]) Name() string { return string(e) }

func (e Event[T]) eventMeta() (string, bool, reflect.Type) {
	return string(e), false, reflect.TypeFor[T]()
}

// Dispatch invokes every in-process ON listener for e and broadcasts only
// if enabled. Pass the command context or a context from WithEvents.
// See Events for error handling.
func (e Event[T]) Dispatch(ctx context.Context, payload T) error {
	name := string(e)
	if !validEventName(name) {
		return fmt.Errorf("origo: invalid event name %q", name)
	}
	return dispatch(ctx, name, "", reflect.TypeFor[T](), payload)
}

// KeyedEvent is a typed domain event scoped by a string key (for example a
// record or room ID). Dispatch runs registered in-process ON listeners and,
// when enabled for broadcast, publishes to "<name>/<key>".
type KeyedEvent[T any] string

// Name returns the base event name.
func (e KeyedEvent[T]) Name() string { return string(e) }

func (e KeyedEvent[T]) eventMeta() (string, bool, reflect.Type) {
	return string(e), true, reflect.TypeFor[T]()
}

// Dispatch invokes every in-process ON listener for e and publishes payload to
// the broker under "<name>/<key>" if enabled. Pass the command context or
// a context from WithEvents. See Events for error handling.
func (e KeyedEvent[T]) Dispatch(ctx context.Context, key string, payload T) error {
	name := string(e)
	if !validEventName(name) {
		return fmt.Errorf("origo: invalid event name %q", name)
	}
	if key == "" {
		return fmt.Errorf("origo: keyed event %q requires a non-empty key", name)
	}
	return dispatch(ctx, name, key, reflect.TypeFor[T](), payload)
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
//
// A listener added with ONQUEUED of origo/queue runs as a job instead.
// Dispatch queues it first, in the database transaction of ctx if there is one, and
// fails without running anything else when it can't: return that error, so that the
// transaction rolls back. With QUEUE_DRIVER=sync the job runs at once, and its failure
// is one of a listener.
type Events struct {
	s           *shared
	definitions map[string]eventDefinition
	listeners   map[string][]func(context.Context, any) error
	queued      map[string][]queuedListener
	enqueue     func(ctx context.Context, listener *Info, in any) error
	broker      Broker
}

type pendingListener struct {
	events []EventSpec
	info   *Info
	bind   func(ev EventSpec) (input func(payload any) any, err error)
	call   func(ctx context.Context, in any) error
}

// queuedListener is a listener of ONQUEUED: Dispatch queues it as a job.
type queuedListener struct {
	info  *Info
	input func(payload any) any
}

// NewEvents creates a standalone dispatcher. Only the listed events may
// leave the process. Bind it with WithEvents before calling Dispatch.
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

type eventsKey struct{}

// WithEvents binds a dispatcher for tests and workers outside the command pipeline.
// Commands and listeners always use their own application's dispatcher.
func WithEvents(ctx context.Context, events *Events) context.Context {
	return context.WithValue(ctx, eventsKey{}, events)
}

func dispatch(ctx context.Context, name, key string, payloadType reflect.Type, payload any) error {
	var e *Events
	if cmd := Current(ctx).Command; cmd != nil {
		e = cmd.s.events
	} else if ctx != nil {
		if e, _ = ctx.Value(eventsKey{}).(*Events); e == nil {
			if s, _ := ctx.Value(appCtxKey{}).(*shared); s != nil {
				e = s.events
			}
		}
	}
	if e == nil {
		return errors.New("origo: Dispatch requires a command context or core.WithEvents")
	}
	if ctx.Err() != nil {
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
	var failed []error // of queued listeners that ran at once
	for _, l := range e.queued[name] {
		if e.enqueue == nil {
			return fmt.Errorf("origo: a listener of event %q is queued, but the app has no queue channel", name)
		}
		err := e.enqueue(ctx, l.info, l.input(payload))
		if _, ran := errors.AsType[channel.JobError](err); ran {
			failed = append(failed, err)
		} else if err != nil {
			return errors.Join(append(failed, fmt.Errorf("origo: queue a listener of event %q: %w", name, err))...)
		}
	}
	err := e.deliverOrDefer(ctx, def, name, key, payload)
	if len(failed) > 0 {
		err = errors.Join(append(failed, err)...)
	}
	return err
}

func (e *Events) deliverOrDefer(ctx context.Context, def eventDefinition, name, key string, payload any) error {
	// Inside a database transaction delivery waits for the commit, so a rollback
	// never reaches listeners or the broker. The payload is kept as is: the
	// caller must not change what it points to until then.
	if b := commit.From(ctx); b != nil {
		return b.Defer(ctx, func(post context.Context) error {
			return e.deliver(post, def, name, key, payload)
		})
	}
	return e.deliver(ctx, def, name, key, payload)
}

// deliver runs the listeners of a validated event, then publishes it.
func (e *Events) deliver(ctx context.Context, def eventDefinition, name, key string, payload any) error {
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

// Events returns the app's Events dispatcher, wired during Build to every ON
// listener and to the application broker.
func (e *Ext[S]) Events() *Events {
	if e == nil || e.n == nil {
		return nil
	}
	return e.n.shared.events
}

// ON attaches the chain to a domain event so its Command runs as an in-process
// listener whenever the event is dispatched. ONQUEUED of origo/queue runs it as a
// background job instead, which survives a crash and is retried: see Events. ON can't be
// in one chain with QUEUE or ONQUEUED.
func (e *Ext[S]) ON(event EventSpec) *S {
	x := e.open()
	if x.n.checkEvent(event) {
		x.n.events = append(x.n.events, event)
	}
	return x.self
}

// ListenQueued makes the Command of the chain a listener of event that runs as the job
// name, for ONQUEUED of queue.Queue.
func (e *Ext[S]) ListenQueued(_ channel.Key, event EventSpec, name string, opts ...ChannelOption) *S {
	x := e.open()
	// The event comes first, so that the errors of connect name ONQUEUED. A chain that is
	// closed or has a job name already keeps what it has: connect refuses the new one.
	if _, taken := x.n.address["queue"]; !taken && !x.n.closed && x.n.checkEvent(event) {
		x.n.queued = event
	}
	return x.connect("queue", name, settings(opts))
}

func (n *node) checkEvent(event EventSpec) bool {
	if isNil(event) {
		n.fail("the event is nil")
		return false
	}
	name, _, _ := event.eventMeta()
	if !validEventName(name) {
		n.fail("invalid event name %q: must be non-empty, contain no '/' or whitespace, and not start with '$'", name)
		return false
	}
	return true
}

// checkQueuedON refuses a job name together with ON, also that of a branch above. ON with
// QUEUE used to queue the listener: running it at once would lose the retries unnoticed. A
// plain ON under a branch with a QUEUE prefix is fine: it has no job name and never was a job. The error suggests name for the job.
func (n *node) checkQueuedON(name string) {
	if _, ok := n.address["queue"]; ok && len(n.allEvents()) > 0 {
		n.fail(`ON and %s can't share a chain, also when ON is on a branch above: write ONQUEUED(event, %q) for a listener that runs as a job, or ON alone for one that runs at once`, n.trigger("queue"), name)
	}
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
func (e *Ext[S]) Subscribe[I, O any, L Failures](event EventSpec, f func(context.Context, I) (O, Result[L])) {
	var l L
	n := e.open().n
	if n.closed {
		return
	}
	n.closed = true
	if len(n.allEvents()) > 0 {
		n.fail("Subscribe cannot be combined with ON")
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

	for _, ch := range []string{"http", "cli", "mcp", "cron", "grpc", "queue"} {
		if _, ok := n.address[ch]; ok {
			n.fail("Subscribe only supports WS, not %s", n.trigger(ch))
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
		Func:   funcName(reflect.ValueOf(f)),
		In:     reflect.TypeFor[I](),
		Out:    outT,
		n:      n,
		s:      n.shared,
		failed: l.list(),
	}
	setAnyRunners(info, compileExecute(info, f))

	sub := &Subscription{
		Event:      eventName,
		Keyed:      keyed,
		Payload:    payloadT,
		Authorizer: info,
	}
	n.subs = append(n.subs, sub)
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
			input, err := pl.bind(ev)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", pl.info.At, err))
				continue
			}
			if pl.info.Address("queue") != "" {
				if s.events.queued == nil {
					s.events.queued = map[string][]queuedListener{}
				}
				s.events.queued[name] = append(s.events.queued[name], queuedListener{pl.info, input})
				continue
			}
			s.events.listeners[name] = append(s.events.listeners[name], func(ctx context.Context, payload any) error {
				return pl.call(ctx, input(payload))
			})
		}
	}

	return errors.Join(errs...)
}

// bindEventListener returns the function that makes the input of cmd, an I, from the
// payload of ev.
func bindEventListener[I, O any](cmd *Command[I, O], ev EventSpec) (func(any) any, error) {
	name, _, payloadT := ev.eventMeta()
	if outT := reflect.TypeFor[O](); outT != reflect.TypeFor[NoOutput]() {
		return nil, fmt.Errorf("event listener for %q must return core.NoOutput, got %v", name, outT)
	}

	inT := reflect.TypeFor[I]()
	if inT == payloadT {
		return func(payload any) any { return payload }, nil
	}

	if inT == noInputT || (cmd.info.input != nil && cmd.info.input.onlyExt) {
		return func(any) any {
			var in I
			return in
		}, nil
	}

	if inT.Kind() == reflect.Struct {
		embedIdx, ok := findEmbeddedPayloadField(inT, payloadT)
		if ok {
			return func(payload any) any {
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
				return in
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

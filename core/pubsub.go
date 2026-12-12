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

// Broker delivers encoded topic payloads to subscribers.
// Topic.Publish and KeyedTopic.Publish marshal the payload once and pass the
// resulting JSON bytes to Publish. deliver must not block.
type Broker interface {
	Publish(ctx context.Context, topic string, data []byte) error
	Subscribe(ctx context.Context, topic string, deliver func([]byte)) (unsubscribe func(), err error)
}

// TopicSpec identifies a typed topic (Topic[T] or KeyedTopic[T]) passed to Subscribe.
type TopicSpec interface {
	Name() string
	topicMeta() (name string, keyed bool, payload reflect.Type)
}

// Topic is an unkeyed typed pub/sub topic. Declare topics in domain packages
// that import only core:
//
//	var TodoCreated = core.Topic[Todo]("todo.created")
type Topic[T any] string

// Name returns the topic's broker name.
func (t Topic[T]) Name() string { return string(t) }

func (t Topic[T]) topicMeta() (string, bool, reflect.Type) {
	return string(t), false, reflect.TypeFor[T]()
}

// Publish encodes payload once using origo's JSON codec and publishes it to b.
func (t Topic[T]) Publish(ctx context.Context, b Broker, payload T) error {
	if b == nil {
		return errors.New("origo: broker is nil")
	}
	name := string(t)
	if !validTopicName(name) {
		return fmt.Errorf("origo: invalid topic name %q", name)
	}
	data, err := channel.MarshalJSON(payload)
	if err != nil {
		return fmt.Errorf("origo: marshal topic %q: %w", name, err)
	}
	return b.Publish(ctx, name, data)
}

// KeyedTopic is a typed pub/sub topic partitioned by key (one stream per key).
// On the broker, messages publish to "<name>/<key>".
//
//	var TodoUpdated = core.KeyedTopic[Todo]("todo.updated")
type KeyedTopic[T any] string

// Name returns the topic's base broker name (without key).
func (t KeyedTopic[T]) Name() string { return string(t) }

func (t KeyedTopic[T]) topicMeta() (string, bool, reflect.Type) {
	return string(t), true, reflect.TypeFor[T]()
}

// Publish encodes payload once using origo's JSON codec and publishes it to b
// under "<name>/<key>".
func (t KeyedTopic[T]) Publish(ctx context.Context, b Broker, key string, payload T) error {
	if b == nil {
		return errors.New("origo: broker is nil")
	}
	name := string(t)
	if !validTopicName(name) {
		return fmt.Errorf("origo: invalid topic name %q", name)
	}
	if key == "" {
		return fmt.Errorf("origo: topic %q key must not be empty", name)
	}
	data, err := channel.MarshalJSON(payload)
	if err != nil {
		return fmt.Errorf("origo: marshal topic %q: %w", name, err)
	}
	return b.Publish(ctx, name+"/"+key, data)
}

func validTopicName(name string) bool {
	return name != "" && !strings.Contains(name, "/") && !strings.HasPrefix(name, "$") && !strings.ContainsAny(name, " \t\r\n")
}

// Subscription describes a topic exposed for subscription on a channel, along
// with its compiled authorizer command.
type Subscription struct {
	Topic      string       // broker topic name (Topic.Name())
	Keyed      bool         // true for KeyedTopic[T], false for Topic[T]
	Payload    reflect.Type // payload type T
	Authorizer *Info        // compiled command that authorizes subscriptions
}

// Subscribe closes the chain with a topic subscription authorized by f.
// Unkeyed topics (Topic[T]) require O to be NoOutput; keyed topics
// (KeyedTopic[T]) require O to be string, returning the authorized key.
func (e *Ext[S]) Subscribe[I, O any, L failures](topic TopicSpec, f func(context.Context, I) (O, Result[L])) {
	var l L
	n := e.open().n
	if n.closed {
		return
	}
	n.closed = true

	if topic == nil {
		n.fail("the topic is nil")
		return
	}
	if f == nil {
		n.fail("the subscribe authorizer is nil")
		return
	}
	topicName, keyed, payloadT := topic.topicMeta()
	if !validTopicName(topicName) {
		n.fail("invalid topic name %q: must be non-empty, contain no '/' or whitespace, and not start with '$'", topicName)
		return
	}

	outT := reflect.TypeFor[O]()
	if keyed {
		if outT != reflect.TypeFor[string]() {
			n.fail("keyed topic %q requires an authorizer returning string, got %v", topicName, outT)
			return
		}
	} else {
		if outT != reflect.TypeFor[NoOutput]() {
			n.fail("unkeyed topic %q requires an authorizer returning core.NoOutput, got %v", topicName, outT)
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
		Topic:      topicName,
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

// MemoryBroker is an in-process Broker using a copy-on-write subscriber table.
// Publish takes no lock, and a deliver callback that unsubscribes cannot deadlock.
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

// Subscribe registers deliver for topic and returns an idempotent unsubscribe function.
func (b *MemoryBroker) Subscribe(ctx context.Context, topic string, deliver func([]byte)) (func(), error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if deliver == nil {
		return nil, errors.New("origo: deliver callback is nil")
	}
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
	}, nil
}

func cloneSubMap(cur *map[string][]*memSub) map[string][]*memSub {
	if cur == nil || len(*cur) == 0 {
		return make(map[string][]*memSub)
	}
	return maps.Clone(*cur)
}

type fanoutBroker struct {
	remote Broker
	local  *MemoryBroker
	mu     sync.Mutex
	topics map[string]*fanoutTopic
}

type fanoutTopic struct {
	refs        int
	ready       chan struct{}
	err         error
	remoteUnsub func()
}

// Fanout wraps a remote Broker so that multiple local subscribers to the same
// topic share one remote subscription, fanned out in-process via MemoryBroker.
// The first local subscriber subscribes remotely and the last unsubscribe cancels
// the remote subscription.
func Fanout(remote Broker) Broker {
	if remote == nil {
		return NewMemoryBroker()
	}
	return &fanoutBroker{
		remote: remote,
		local:  NewMemoryBroker(),
		topics: make(map[string]*fanoutTopic),
	}
}

func (f *fanoutBroker) Publish(ctx context.Context, topic string, data []byte) error {
	return f.remote.Publish(ctx, topic, data)
}

func (f *fanoutBroker) Subscribe(ctx context.Context, topic string, deliver func([]byte)) (func(), error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if deliver == nil {
		return nil, errors.New("origo: deliver callback is nil")
	}

	// Register the local subscriber first so messages delivered immediately during
	// remote.Subscribe are never missed.
	localUnsub, err := f.local.Subscribe(context.WithoutCancel(ctx), topic, deliver)
	if err != nil {
		return nil, err
	}

	f.mu.Lock()
	ft := f.topics[topic]
	if ft == nil {
		ft = &fanoutTopic{refs: 1, ready: make(chan struct{})}
		f.topics[topic] = ft
		f.mu.Unlock()

		// Decouple the shared remote subscription from the first caller's cancel
		// so its disconnect does not kill other local subscribers on this topic.
		subCtx, subCancel := context.WithCancel(context.WithoutCancel(ctx))
		rawRemoteUnsub, subErr := f.remote.Subscribe(subCtx, topic, func(data []byte) {
			_ = f.local.Publish(subCtx, topic, data)
		})
		var remoteUnsub func()
		if subErr != nil {
			subCancel()
		} else {
			remoteUnsub = func() {
				subCancel()
				if rawRemoteUnsub != nil {
					rawRemoteUnsub()
				}
			}
		}

		var cancelNow func()
		f.mu.Lock()
		ft.err = subErr
		if subErr != nil {
			delete(f.topics, topic)
		} else if ft.refs == 0 {
			// All waiters already canceled while remote.Subscribe was in flight.
			if f.topics[topic] == ft {
				delete(f.topics, topic)
			}
			cancelNow = remoteUnsub
		} else {
			ft.remoteUnsub = remoteUnsub
		}
		close(ft.ready)
		f.mu.Unlock()

		if cancelNow != nil {
			cancelNow()
		}
		if subErr != nil {
			localUnsub()
			return nil, subErr
		}
		return f.makeUnsub(topic, ft, localUnsub), nil
	}

	ft.refs++
	f.mu.Unlock()

	if ctx != nil {
		select {
		case <-ft.ready:
		case <-ctx.Done():
			localUnsub()
			f.releaseRef(topic, ft)
			return nil, ctx.Err()
		}
	} else {
		<-ft.ready
	}

	if ft.err != nil {
		localUnsub()
		f.releaseRef(topic, ft)
		return nil, ft.err
	}
	return f.makeUnsub(topic, ft, localUnsub), nil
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
	var remoteUnsub func()
	f.mu.Lock()
	ft.refs--
	if ft.refs <= 0 && f.topics[topic] == ft {
		delete(f.topics, topic)
		remoteUnsub = ft.remoteUnsub
		ft.remoteUnsub = nil
	}
	f.mu.Unlock()
	if remoteUnsub != nil {
		remoteUnsub()
	}
}

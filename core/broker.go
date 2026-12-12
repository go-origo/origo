package core

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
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

// MemoryBroker is an in-process Broker. Each topic keeps its own copy-on-write
// subscriber list, so subscribing costs O(subscribers of that topic), not
// O(all topics). Publish calls subscribers synchronously in registration order
// without holding a lock. A callback can unsubscribe itself. Concurrent
// publishes can overlap.
type MemoryBroker struct {
	topics sync.Map // string -> *memTopic
}

type memTopic struct {
	mu   sync.Mutex
	subs atomic.Pointer[[]*memSub]
	// dead is set under mu once the topic is removed from the map, so a
	// subscriber that loaded it concurrently retries with a fresh one.
	dead bool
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
	t, ok := b.topics.Load(topic)
	if !ok {
		return nil
	}
	subs := t.(*memTopic).subs.Load()
	if subs == nil {
		return nil
	}
	for _, sub := range *subs {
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

	var t *memTopic
	for {
		v, _ := b.topics.LoadOrStore(topic, &memTopic{})
		t = v.(*memTopic)
		t.mu.Lock()
		if !t.dead {
			break
		}
		t.mu.Unlock()
	}
	var next []*memSub
	if cur := t.subs.Load(); cur != nil {
		next = append(slices.Clone(*cur), sub)
	} else {
		next = []*memSub{sub}
	}
	t.subs.Store(&next)
	t.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			sub.active.Store(false)
			t.mu.Lock()
			defer t.mu.Unlock()
			cur := *t.subs.Load()
			idx := slices.Index(cur, sub)
			if idx < 0 {
				return
			}
			if len(cur) == 1 {
				t.dead = true
				b.topics.CompareAndDelete(topic, t)
				t.subs.Store(nil)
				return
			}
			updated := slices.Delete(slices.Clone(cur), idx, idx+1)
			t.subs.Store(&updated)
		})
	}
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

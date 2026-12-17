// Package redis is a core.Broker on Redis Pub/Sub, on go-redis, so that every
// instance of an app sees the events the others publish:
//
//	b, err := redis.Open(os.Getenv("BROKER_URL"), "myapp:prod:")
//	if err != nil { ... }
//	defer b.Close()
//	cfg.Broker = b
//
// Every topic is the Redis channel prefix+topic, so apps and environments that
// share a server stay apart with their own prefix. Each instance holds one Pub/Sub
// connection and one Redis subscription per topic, however many local subscribers
// it has.
//
// Delivery is at most once. A message published while an instance is
// disconnected is lost for that instance: on a lost connection (a failed read or
// an unanswered ping) it reconnects with bounded, jittered backoff and subscribes
// again to the topics that still have subscribers, never to those unsubscribed
// meanwhile. Publish is never retried, since a command that timed out may have run.
//
// Callbacks run on the connection's reader one after the other, so a callback
// must not block (ws queues each frame and drops a slow client) and must not call
// Close.
//
// It is a separate module, so that go-redis stays out of apps that do not use it.
package redis

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"strings"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/go-origo/origo/core"
)

// ErrClosed is returned by Publish and Subscribe after Close.
var ErrClosed = errors.New("redis: broker is closed")

const (
	pingEvery  = 3 * time.Second
	minBackoff = 100 * time.Millisecond
	maxBackoff = 5 * time.Second
	opTimeout  = 5 * time.Second
)

// Broker is a core.Broker on Redis Pub/Sub. It is safe for concurrent use.
type Broker struct {
	client goredis.UniversalClient
	owned  bool
	prefix string
	local  core.MemoryBroker

	mu     sync.Mutex
	ps     *goredis.PubSub
	topics map[string]*topic
	closed bool
	done   chan struct{} // closed by Close
	exited chan struct{} // closed when the reader returns
}

type topic struct {
	refs  int
	ready chan struct{} // closed once Redis confirms the subscription
	once  sync.Once
}

var _ core.Broker = (*Broker)(nil)

// Open connects to the server of url (redis://user:password@host:6379/0, or
// rediss:// for TLS; the query takes go-redis's ParseURL options) and returns a
// broker whose Close closes the connections.
func Open(url, prefix string) (*Broker, error) {
	if err := checkPrefix(prefix); err != nil {
		return nil, err
	}
	opts, err := goredis.ParseURL(url)
	if err != nil {
		// go-redis's message can quote the URL, password included.
		return nil, errors.New("redis: invalid URL: use redis://user:password@host:6379/0, or rediss:// for TLS")
	}
	opts.MaxRetries = -1
	opts.ContextTimeoutEnabled = true
	b, err := New(goredis.NewClient(opts), prefix)
	if err != nil {
		return nil, err
	}
	b.owned = true
	return b, nil
}

// New returns a broker on a client of yours, such as a cluster or Sentinel
// client. You close the client after Close. Set its MaxRetries to -1: a publish
// sent twice is delivered twice.
func New(client goredis.UniversalClient, prefix string) (*Broker, error) {
	if client == nil {
		return nil, errors.New("redis: client is nil")
	}
	if err := checkPrefix(prefix); err != nil {
		return nil, err
	}
	b := &Broker{
		client: client,
		prefix: prefix,
		topics: make(map[string]*topic),
		ps:     client.Subscribe(context.Background()),
		done:   make(chan struct{}),
		exited: make(chan struct{}),
	}
	go b.read()
	return b, nil
}

// checkPrefix requires a namespace, so that two apps on one server never share
// topics by accident.
func checkPrefix(prefix string) error {
	if strings.TrimSpace(prefix) == "" {
		return errors.New("redis: prefix is required, such as \"myapp:prod:\"")
	}
	if strings.ContainsAny(prefix, " \t\r\n") {
		return errors.New("redis: prefix must not contain whitespace")
	}
	return nil
}

// Publish sends data to the subscribers of topic on every instance.
func (b *Broker) Publish(ctx context.Context, topic string, data []byte) error {
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return ErrClosed
	}
	return b.client.Publish(ctx, b.prefix+topic, data).Err()
}

// Subscribe returns once Redis has confirmed the subscription, so that any
// publish that starts afterwards reaches deliver.
func (b *Broker) Subscribe(ctx context.Context, name string, deliver func([]byte)) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if deliver == nil {
		return nil, errors.New("redis: deliver callback is nil")
	}
	localUnsub, _ := b.local.Subscribe(ctx, name, deliver)

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		localUnsub()
		return nil, ErrClosed
	}
	t := b.topics[name]
	if t == nil {
		t = &topic{ready: make(chan struct{})}
		b.topics[name] = t
		// Under mu, so that SUBSCRIBE and UNSUBSCRIBE of one topic reach Redis in order.
		if err := b.ps.Subscribe(ctx, b.prefix+name); err != nil {
			delete(b.topics, name)
			b.unsubscribeLocked(context.WithoutCancel(ctx), name)
			b.mu.Unlock()
			localUnsub()
			return nil, err
		}
	}
	t.refs++
	b.mu.Unlock()

	unsub := b.unsubscriber(name, t, localUnsub) //nolint:contextcheck // unsubscribe outlives ctx by contract
	select {
	case <-t.ready:
		return unsub, nil
	case <-ctx.Done():
		unsub()
		return nil, ctx.Err()
	case <-b.done:
		unsub()
		return nil, ErrClosed
	}
}

func (b *Broker) unsubscriber(name string, t *topic, localUnsub func()) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			localUnsub()
			b.mu.Lock()
			defer b.mu.Unlock()
			t.refs--
			if t.refs > 0 || b.topics[name] != t {
				return
			}
			delete(b.topics, name)
			if !b.closed {
				b.unsubscribeLocked(context.Background(), name)
			}
		})
	}
}

// unsubscribeLocked drops name from the connection. go-redis forgets the channel
// before it writes, so a reconnect never brings it back even if the write fails.
func (b *Broker) unsubscribeLocked(ctx context.Context, name string) {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	_ = b.ps.Unsubscribe(ctx, b.prefix+name)
}

// Close stops deliveries, which have all returned when it returns, and closes the
// connections of a broker from Open. It is safe to call repeatedly.
func (b *Broker) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		<-b.exited
		return nil
	}
	b.closed = true
	close(b.done)
	err := b.ps.Close()
	b.mu.Unlock()
	<-b.exited
	if b.owned {
		err = errors.Join(err, b.client.Close())
	}
	return err
}

// read receives on the current connection until Close, replacing it after a
// failure or an unanswered ping.
func (b *Broker) read() {
	defer close(b.exited)
	ctx := context.Background()
	failures := 0
	pinged := false
	for {
		b.mu.Lock()
		ps := b.ps
		b.mu.Unlock()

		msg, err := ps.ReceiveTimeout(ctx, pingEvery)
		if err == nil {
			failures, pinged = 0, false
			b.handle(msg)
			continue
		}
		select {
		case <-b.done:
			return
		default:
		}
		if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() && !pinged {
			pinged = true
			pctx, cancel := context.WithTimeout(ctx, opTimeout)
			err = ps.Ping(pctx)
			cancel()
			if err == nil {
				continue
			}
		}
		// The connection failed or did not answer: wait, then start over on a new one.
		pinged = false
		failures++
		select {
		case <-time.After(backoff(failures)):
		case <-b.done:
			return
		}
		b.reconnect()
	}
}

// backoff doubles from minBackoff to maxBackoff, with a random half of it as
// jitter so that instances restarted together don't reconnect together.
func backoff(failures int) time.Duration {
	d := maxBackoff
	if failures < 7 {
		d = min(maxBackoff, minBackoff<<(failures-1))
	}
	return d/2 + rand.N(d/2+1) //nolint:gosec // jitter, not a secret
}

// reconnect replaces the connection with one subscribed to the topics that still
// have subscribers.
func (b *Broker) reconnect() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	_ = b.ps.Close()
	channels := make([]string, 0, len(b.topics))
	for name := range b.topics {
		channels = append(channels, b.prefix+name)
	}
	// go-redis records the channels even when the write fails, and subscribes on
	// the next read that connects.
	b.ps = b.client.Subscribe(context.Background(), channels...)
}

func (b *Broker) handle(msg any) {
	switch m := msg.(type) {
	case *goredis.Message:
		name, ok := strings.CutPrefix(m.Channel, b.prefix)
		if ok {
			_ = b.local.Publish(context.Background(), name, []byte(m.Payload))
		}
	case *goredis.Subscription:
		if m.Kind != "subscribe" {
			return
		}
		b.mu.Lock()
		t := b.topics[strings.TrimPrefix(m.Channel, b.prefix)]
		b.mu.Unlock()
		// ponytail: a late confirmation of a topic unsubscribed and subscribed again
		// can release the new Subscribe a moment early; count confirmations if that matters.
		if t != nil {
			t.once.Do(func() { close(t.ready) })
		}
	}
}

package ws

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
)

func TestUnmaskMatchesReference(t *testing.T) {
	key := [4]byte{0x37, 0xfa, 0x21, 0x3d}
	for _, n := range []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 15, 16, 31, 32, 33, 1025, 1 << 20} {
		got := make([]byte, n)
		for i := range got {
			got[i] = byte(i*31 + 7)
		}
		want := bytes.Clone(got)
		for i := range want {
			want[i] ^= key[i&3]
		}
		unmask(got, key)
		if !bytes.Equal(got, want) {
			t.Fatalf("unmask(len=%d) mismatch", n)
		}
	}
}

const subscribeCreated = `{"id":1,"method":"$subscribe","input":{"topic":"todo.created"}}`

func TestHubSharesSingleBrokerSubscription(t *testing.T) {
	broker := newTrackedBroker()
	srv, _, ctx := newPubSubServer(t, broker, Config{})
	first := dial(t, srv, http.Header{"X-Token": {"ada"}})
	last := dial(t, srv, http.Header{"X-Token": {"bob"}})
	// A broadcast primes the snapshot before the next connection joins.
	clients := []*client{first, last}
	for i, c := range clients {
		if ack := c.call(t, subscribeCreated); ack["output"] == nil {
			t.Fatalf("subscribe = %v", ack)
		}
		if err := todoCreatedEvent.Dispatch(ctx, pubTodo{ID: i, Title: "Shared"}); err != nil {
			t.Fatal(err)
		}
		for _, reader := range clients[:i+1] {
			if op, push := reader.read(t); op != opText || !bytes.Contains(push, []byte(`"title":"Shared"`)) {
				t.Fatalf("shared push = (%d, %s)", op, push)
			}
		}
	}
	if got := broker.active.Load(); got != 1 {
		t.Fatalf("active subscriptions = %d, want 1", got)
	}

	const unsubscribe = `{"id":2,"method":"$unsubscribe","input":{"topic":"todo.created"}}`
	if ack := first.call(t, unsubscribe); ack["output"] == nil {
		t.Fatalf("unsubscribe = %v", ack)
	}
	if err := todoCreatedEvent.Dispatch(ctx, pubTodo{ID: 1, Title: "Last"}); err != nil {
		t.Fatal(err)
	}
	if op, push := last.read(t); op != opText || string(push) != `{"topic":"todo.created","data":{"id":1,"title":"Last"}}` {
		t.Fatalf("last push = (%d, %s)", op, push)
	}
	if ack := last.call(t, unsubscribe); ack["output"] == nil {
		t.Fatalf("unsubscribe = %v", ack)
	}
	if got := broker.active.Load(); got != 0 {
		t.Fatalf("active subscriptions after last unsubscribe = %d", got)
	}
}

func TestHubMixedDeflateAndOpcodes(t *testing.T) {
	srv, _, ctx := newPubSubServer(t, newTrackedBroker(), Config{Compression: true})
	clients := make(map[byte]*client)
	for _, op := range []byte{opText, opBinary, opText | rsv1Bit, opBinary | rsv1Bit} {
		headers := http.Header{"X-Token": {"ada"}}
		if op&rsv1Bit != 0 {
			headers.Set("Sec-WebSocket-Extensions", "permessage-deflate")
		}
		c := dial(t, srv, headers)
		c.send(t, true, op&^rsv1Bit, []byte(subscribeCreated))
		if ack := c.reply(t, op&^rsv1Bit); ack["output"] == nil {
			t.Fatalf("subscribe = %v", ack)
		}
		clients[op] = c
	}

	for _, title := range []string{"tiny", strings.Repeat("compressible-payload-", 30)} {
		if err := todoCreatedEvent.Dispatch(ctx, pubTodo{ID: 1, Title: title}); err != nil {
			t.Fatal(err)
		}
		want := `{"topic":"todo.created","data":{"id":1,"title":"` + title + `"}}`
		for wantOp, c := range clients {
			if len(want) < compressMin {
				wantOp &^= rsv1Bit
			}
			if op, push := c.read(t); op != wantOp || string(push) != want {
				t.Fatalf("push = (%d, %s), want (%d, %s)", op, push, wantOp, want)
			}
		}
	}
}

func TestHubSlowConsumerDoesNotBlockHealthyReaders(t *testing.T) {
	srv, _, ctx := newPubSubServer(t, newTrackedBroker(), Config{MaxPending: 2, IdleTimeout: NoTimeout})
	slow := dial(t, srv, http.Header{"X-Token": {"ada"}})
	healthy := dial(t, srv, http.Header{"X-Token": {"ada"}})
	for _, c := range []*client{slow, healthy} {
		if ack := c.call(t, subscribeCreated); ack["output"] == nil {
			t.Fatalf("subscribe = %v", ack)
		}
	}

	// Only the healthy reader drains its queue during the burst.
	big := pubTodo{Title: strings.Repeat("z", 32*1024)}
	for i := range 300 {
		big.ID = i
		if err := todoCreatedEvent.Dispatch(ctx, big); err != nil {
			t.Fatal(err)
		}
		if op, _ := healthy.read(t); op != opText {
			t.Fatalf("healthy client got op %d at %d", op, i)
		}
	}
	slow.expectClose(t, closeTryAgainLater)
}

type setupBroker struct {
	*blockedBroker
	ctx context.Context
}

func (b *setupBroker) Subscribe(ctx context.Context, topic string, deliver func([]byte)) (func(), error) {
	b.ctx = ctx
	return b.blockedBroker.Subscribe(ctx, topic, deliver)
}

func TestHubSetup(t *testing.T) {
	for _, name := range []string{"failure and retry", "first waiter leaves", "both waiters leave"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				broker := &setupBroker{blockedBroker: &blockedBroker{
					trackedBroker: newTrackedBroker(), release: make(chan struct{}),
				}}
				s := New(Config{})
				s.broker = broker
				key := subKey{topic: "todo.created"}
				type sessionKey struct{}
				join := func(ctx context.Context) (*connSubs, <-chan error) {
					cs := newConnSubs(1, func() {}, func() {})
					done := make(chan error, 1)
					go func() { done <- cs.subscribe(ctx, s, key, key.topic, opText) }()
					synctest.Wait()
					return cs, done
				}
				first, a := join(context.WithValue(t.Context(), sessionKey{}, "first"))
				last, b := join(t.Context())
				if broker.calls != 1 {
					t.Fatalf("broker.Subscribe calls = %d, want 1", broker.calls)
				}
				if broker.ctx.Value(sessionKey{}) != nil {
					t.Fatal("shared setup inherited the first connection's session")
				}

				if name == "failure and retry" {
					broker.failSub.Store(true)
					close(broker.release)
					for _, done := range []<-chan error{a, b} {
						if err := <-done; !errors.Is(err, errBrokerUnavailable) {
							t.Fatalf("setup error = %v, want broker_unavailable", err)
						}
					}
					broker.failSub.Store(false)
					if err := first.subscribe(t.Context(), s, key, key.topic, opText); err != nil {
						t.Fatalf("retry failed: %v", err)
					}
					if broker.calls != 2 || broker.active.Load() != 1 {
						t.Fatalf("retry calls = %d, active = %d", broker.calls, broker.active.Load())
					}
					first.closeAll()
					return
				}

				first.closeAll()
				if err := <-a; !errors.Is(err, errShuttingDown) || broker.ctx.Err() != nil {
					t.Fatalf("first waiter = %v, setup = %v", err, broker.ctx.Err())
				}
				if name == "both waiters leave" {
					last.closeAll()
					if err := <-b; !errors.Is(err, errShuttingDown) || broker.ctx.Err() == nil {
						t.Fatalf("last waiter = %v, setup = %v", err, broker.ctx.Err())
					}
					// Even a late success must release the abandoned subscription.
					close(broker.release)
					synctest.Wait()
				} else {
					close(broker.release)
					if err := <-b; err != nil {
						t.Fatal(err)
					}
					if err := broker.Publish(t.Context(), key.topic, []byte("{}")); err != nil {
						t.Fatal(err)
					}
					if len(first.outbound) != 0 || len(last.outbound) != 1 {
						t.Fatal("push should reach only the remaining waiter")
					}
					last.closeAll()
				}
				if got := broker.active.Load(); got != 0 {
					t.Fatalf("active subscriptions after close = %d", got)
				}
			})
		})
	}
}

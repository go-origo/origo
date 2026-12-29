package redis_test

import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/broker/redis"
	"github.com/go-origo/origo/core"
)

// servers are the Redis servers of a test: always an in-process miniredis, and the
// server of ORIGO_TEST_REDIS_URL when it is set.
func servers(t *testing.T, f func(t *testing.T, url string)) {
	t.Run("miniredis", func(t *testing.T) { f(t, "redis://"+miniredis.RunT(t).Addr()) })
	t.Run("redis", func(t *testing.T) {
		url := os.Getenv("ORIGO_TEST_REDIS_URL")
		if url == "" {
			t.Skip("ORIGO_TEST_REDIS_URL is not set")
		}
		f(t, url)
	})
}

// prefix is a namespace no other test run uses.
func prefix(t *testing.T) string {
	return t.Name() + ":" + time.Now().Format(time.RFC3339Nano) + ":"
}

func open(t *testing.T, url, prefix string) *redis.Broker {
	t.Helper()
	b, err := redis.Open(url, prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

// inbox collects deliveries.
type inbox chan string

func (in inbox) deliver(data []byte) { in <- string(data) }

func (in inbox) want(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-in:
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%q was not delivered", want)
	}
}

func (in inbox) none(t *testing.T) {
	t.Helper()
	select {
	case got := <-in:
		t.Fatalf("unexpected delivery %q", got)
	case <-time.After(100 * time.Millisecond):
	}
}

func subscribe(t *testing.T, b *redis.Broker, topic string) (inbox, func()) {
	t.Helper()
	in := make(inbox, 16)
	unsub, err := b.Subscribe(t.Context(), topic, in.deliver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unsub)
	return in, unsub
}

func TestConfig(t *testing.T) {
	for _, tc := range []struct{ url, prefix, want string }{
		{"redis://localhost:6379/0", "", "prefix is required"},
		{"redis://localhost:6379/0", "a b:", "whitespace"},
		{"http://user:secret@localhost", "app:", "invalid URL"},
	} {
		_, err := redis.Open(tc.url, tc.prefix)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret") {
			t.Errorf("Open(%q, %q) = %v, want %q", tc.url, tc.prefix, err, tc.want)
		}
	}
	if _, err := redis.New(nil, "app:"); err == nil {
		t.Error("New accepted a nil client")
	}
}

func TestInstancesShareTopics(t *testing.T) {
	servers(t, func(t *testing.T, url string) {
		p := prefix(t)
		a, b, other := open(t, url, p), open(t, url, p), open(t, url, p+"other:")
		inA, _ := subscribe(t, a, "room/1")
		inA2, unsubA2 := subscribe(t, a, "room/1")
		inOther, _ := subscribe(t, other, "room/1")

		if err := b.Publish(t.Context(), "room/1", []byte("hi")); err != nil {
			t.Fatal(err)
		}
		inA.want(t, "hi")
		inA2.want(t, "hi")
		inOther.none(t)

		// One local subscriber leaving keeps the shared Redis subscription.
		unsubA2()
		unsubA2()
		if err := b.Publish(t.Context(), "room/1", []byte("again")); err != nil {
			t.Fatal(err)
		}
		inA.want(t, "again")
		inA2.none(t)
	})
}

func TestUnsubscribeAndClose(t *testing.T) {
	servers(t, func(t *testing.T, url string) {
		p := prefix(t)
		a, b := open(t, url, p), open(t, url, p)
		in, unsub := subscribe(t, a, "t")
		unsub()
		// Subscribing again after the last subscriber left works.
		in2, _ := subscribe(t, a, "t")
		if err := b.Publish(t.Context(), "t", []byte("x")); err != nil {
			t.Fatal(err)
		}
		in2.want(t, "x")
		in.none(t)

		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Subscribe(t.Context(), "t", in.deliver); err != redis.ErrClosed {
			t.Fatalf("Subscribe after Close: %v", err)
		}
		if err := a.Publish(t.Context(), "t", nil); err != redis.ErrClosed {
			t.Fatalf("Publish after Close: %v", err)
		}
		if err := b.Publish(t.Context(), "t", []byte("late")); err != nil {
			t.Fatal(err)
		}
		in2.none(t)
	})
}

func TestSubscribeCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	b := open(t, "redis://"+miniredis.RunT(t).Addr(), "app:")
	if _, err := b.Subscribe(ctx, "t", func([]byte) {}); err != context.Canceled {
		t.Fatalf("got %v", err)
	}
	if _, err := b.Subscribe(t.Context(), "t", nil); err == nil {
		t.Fatal("accepted a nil callback")
	}
}

func TestSubscribeFailsWhileDown(t *testing.T) {
	s := miniredis.RunT(t)
	b := open(t, "redis://"+s.Addr(), "app:")
	s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := b.Subscribe(ctx, "t", func([]byte) {}); err == nil {
		t.Fatal("subscribed with the server down")
	}
}

// TestReconnect restarts the server: the broker subscribes again to the topics
// that still have subscribers, and not to the one unsubscribed during the outage.
func TestReconnect(t *testing.T) {
	s := miniredis.RunT(t)
	url := "redis://" + s.Addr()
	a, pub := open(t, url, "app:"), open(t, url, "app:")
	kept, _ := subscribe(t, a, "kept")
	gone, unsubGone := subscribe(t, a, "gone")

	s.Close()
	unsubGone()
	if err := s.Restart(); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		if err := pub.Publish(t.Context(), "kept", []byte("back")); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-kept:
			if got != "back" {
				t.Fatalf("got %q", got)
			}
		case <-time.After(100 * time.Millisecond):
			if time.Now().After(deadline) {
				t.Fatal("no delivery after the restart")
			}
			continue
		}
		break
	}
	if n := s.PubSubNumSub("app:gone")["app:gone"]; n != 0 {
		t.Fatalf("an unsubscribed topic came back: %d subscribers", n)
	}
	if err := pub.Publish(t.Context(), "gone", []byte("x")); err != nil {
		t.Fatal(err)
	}
	gone.none(t)
}

func TestConcurrent(t *testing.T) {
	url := "redis://" + miniredis.RunT(t).Addr()
	a, b := open(t, url, "app:"), open(t, url, "app:")
	var wg sync.WaitGroup
	var got atomic.Int64
	for i := range 20 {
		wg.Go(func() {
			topic := []string{"x", "y"}[i%2]
			unsub, err := a.Subscribe(t.Context(), topic, func([]byte) { got.Add(1) })
			if err != nil {
				t.Error(err)
				return
			}
			_ = b.Publish(t.Context(), topic, []byte("m"))
			go unsub()
			unsub()
		})
	}
	wg.Wait()
	_ = a.Close()
}

// TestTwoApps runs two origo apps on one server: a broadcast event dispatched on B
// reaches subscribers of A on its topic, and A's own listener does not run.
func TestTwoApps(t *testing.T) {
	servers(t, func(t *testing.T, url string) {
		type note struct {
			Text string `json:"text"`
		}
		created := core.KeyedEvent[note]("created")
		p := prefix(t)
		var listened [2]atomic.Int64
		brokers := [2]*redis.Broker{open(t, url, p), open(t, url, p)}
		newApp := func(i int) *core.App {
			app, err := origo.New(origo.Options[core.App]{
				Env:    origo.NewEnv(nil),
				Config: origo.Config{Broker: brokers[i], Broadcast: []core.EventSpec{created}},
				Register: func(a *core.App) {
					a.ON(created).Command(func(context.Context, note) (core.NoOutput, core.NoErrors) {
						listened[i].Add(1)
						return core.NoOutput{}, nil
					})
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			return app
		}
		newApp(0)
		appB := newApp(1)

		// The topic a WebSocket client of A subscribes to.
		in, _ := subscribe(t, brokers[0], "created/7")
		other, _ := subscribe(t, brokers[0], "created/8")
		if err := created.Dispatch(core.WithEvents(t.Context(), appB.Events()), "7", note{"hi"}); err != nil {
			t.Fatal(err)
		}
		in.want(t, `{"text":"hi"}`)
		other.none(t)
		if listened[0].Load() != 0 || listened[1].Load() != 1 {
			t.Fatalf("listeners ran A=%d B=%d times", listened[0].Load(), listened[1].Load())
		}
	})
}

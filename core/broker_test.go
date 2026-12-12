package core_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/go-origo/origo/core"
)

// Both configurations use synchronous in-process delivery.
func TestLocalBrokerContract(t *testing.T) {
	for _, tc := range []struct {
		name      string
		newBroker func() core.Broker
	}{
		{"memory", func() core.Broker { return core.NewMemoryBroker() }},
		{"fanout", func() core.Broker { return core.Fanout(core.NewMemoryBroker()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("cancellation", func(t *testing.T) { checkBrokerCancellation(t, tc.newBroker()) })
			t.Run("delivery", func(t *testing.T) { checkBrokerDelivery(t, tc.newBroker()) })
			t.Run("concurrent unsubscribe", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { checkBrokerUnsubscribe(t, tc.newBroker()) })
			})
		})
	}
}

func checkBrokerCancellation(t *testing.T, b core.Broker) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	unexpected := func([]byte) { t.Error("unexpected delivery") }
	if u, err := b.Subscribe(ctx, "events", unexpected); !errors.Is(err, context.Canceled) || u != nil {
		t.Errorf("canceled Subscribe returned unsubscribe=%t, err=%v", u != nil, err)
	}
	if u, err := b.Subscribe(t.Context(), "events", nil); err == nil || u != nil {
		t.Errorf("nil callback returned unsubscribe=%t, err=%v", u != nil, err)
	}
	if err := b.Publish(t.Context(), "events", []byte("1")); err != nil {
		t.Fatal(err)
	}
	u, err := b.Subscribe(t.Context(), "events", unexpected)
	if err != nil {
		t.Fatal(err)
	}
	defer u()
	if err := b.Publish(ctx, "events", []byte("2")); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled Publish = %v", err)
	}
}

func checkBrokerDelivery(t *testing.T, b core.Broker) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var got []string
	var first func()
	var err error
	first, err = b.Subscribe(ctx, "events/1", func(data []byte) {
		got = append(got, "first:"+string(data))
		first()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer first()
	second, err := b.Subscribe(ctx, "events/1", func(data []byte) { got = append(got, "second:"+string(data)) })
	if err != nil {
		t.Fatal(err)
	}
	defer second()
	cancel()
	for _, event := range []struct{ topic, data string }{
		{"events", "0"}, {"events/10", "0"},
		{"events/1", "1"}, {"events/1", "2"},
	} {
		if err := b.Publish(t.Context(), event.topic, []byte(event.data)); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"first:1", "second:1", "second:2"}; !slices.Equal(got, want) {
		t.Errorf("deliveries = %v, want %v", got, want)
	}
}

func checkBrokerUnsubscribe(t *testing.T, b core.Broker) {
	release := make(chan struct{})
	var calls atomic.Int32
	unsub, err := b.Subscribe(t.Context(), "events", func([]byte) {
		calls.Add(1)
		<-release
	})
	if err != nil {
		t.Fatal(err)
	}
	publish := func() {
		if err := b.Publish(t.Context(), "events", []byte("1")); err != nil {
			t.Error(err)
		}
	}
	go publish()
	go publish()
	synctest.Wait()
	if got := calls.Load(); got != 2 {
		t.Errorf("in-flight deliveries = %d, want 2", got)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(unsub)
	}
	wg.Wait()
	close(release)
	synctest.Wait()
	publish()
	if got := calls.Load(); got != 2 {
		t.Errorf("deliveries = %d, want only the two in-flight calls", got)
	}
}

// TestMemoryBrokerSubscribeWhileTopicEmpties races subscribers against the
// last unsubscribe of the same topic. A subscription that lands on a topic
// being removed would never see a publish.
func TestMemoryBrokerSubscribeWhileTopicEmpties(t *testing.T) {
	broker := core.NewMemoryBroker()
	ctx := context.Background()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 2000 {
				var got atomic.Int32
				unsub, err := broker.Subscribe(ctx, "shared", func([]byte) { got.Add(1) })
				if err != nil {
					t.Error(err)
					return
				}
				if err := broker.Publish(ctx, "shared", nil); err != nil {
					t.Error(err)
				}
				unsub()
				if got.Load() == 0 {
					t.Error("subscription missed a publish made after Subscribe returned")
					return
				}
			}
		})
	}
	wg.Wait()
}

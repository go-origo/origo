package core_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/go-origo/origo/core"
)

// BenchmarkMemoryBrokerChurn subscribes and unsubscribes one new topic while
// n other topics stay active, the pattern of keyed per-user subscriptions.
func BenchmarkMemoryBrokerChurn(b *testing.B) {
	ctx := context.Background()
	for _, n := range []int{1, 100, 1000, 10000} {
		b.Run(fmt.Sprint("topics=", n), func(b *testing.B) {
			broker := core.NewMemoryBroker()
			for i := range n {
				if _, err := broker.Subscribe(ctx, fmt.Sprint("t/", i), func([]byte) {}); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				unsub, err := broker.Subscribe(ctx, "churn", func([]byte) {})
				if err != nil {
					b.Fatal(err)
				}
				unsub()
			}
		})
	}
}

func BenchmarkMemoryBrokerPublish(b *testing.B) {
	ctx := context.Background()
	broker := core.NewMemoryBroker()
	for i := range 10000 {
		_, _ = broker.Subscribe(ctx, fmt.Sprint("t/", i), func([]byte) {})
	}
	for range 10 {
		_, _ = broker.Subscribe(ctx, "hot", func([]byte) {})
	}
	data := []byte(`{"id":1}`)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = broker.Publish(ctx, "hot", data)
		}
	})
}

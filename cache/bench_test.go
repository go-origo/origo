package cache_test

import (
	"context"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/core"
)

// The package functions must cost no more than the same call on the store itself.
func BenchmarkDefaultStore(b *testing.B) {
	one := func(context.Context) (int, error) { return 1, nil }
	for name, op := range map[string]func(ctx context.Context) error{
		"Get":       func(ctx context.Context) error { _, _, err := cache.Get[int](ctx, "k"); return err },
		"Put":       func(ctx context.Context) error { return cache.Put(ctx, "k", 1, time.Hour) },
		"Remember":  func(ctx context.Context) error { _, err := cache.Remember(ctx, "k", time.Hour, one); return err },
		"Increment": func(ctx context.Context) error { _, err := cache.Increment(ctx, "n", 1, time.Hour); return err },
	} {
		b.Run(name, func(b *testing.B) {
			inApp(b, func(ctx context.Context) {
				b.ReportAllocs()
				for b.Loop() {
					if err := op(ctx); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}

func BenchmarkHitLimits(b *testing.B) {
	high := cache.Limit{Max: 1_000_000_000, Per: time.Hour}
	inApp(b, func(ctx context.Context) {
		b.Run("Serial", func(b *testing.B) {
			_ = cache.Clear(ctx, "hit", "k")
			b.ReportAllocs()
			for b.Loop() {
				if err := cache.Hit(ctx, "hit", "k", high); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("Parallel", func(b *testing.B) {
			_ = cache.Clear(ctx, "hit", "k")
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					if err := cache.Hit(ctx, "hit", "k", high); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
		b.Run("Refused", func(b *testing.B) {
			once := cache.Limit{Max: 1, Per: 24 * time.Hour}
			_ = cache.Clear(ctx, "refused", "k")
			_ = cache.Hit(ctx, "refused", "k", once)
			b.ReportAllocs()
			for b.Loop() {
				if err := cache.Hit(ctx, "refused", "k", once); err == nil {
					b.Fatal("the call was let through")
				}
			}
		})
	})
}

// inApp runs f inside a command of an app with the default configuration.
func inApp(b *testing.B, f func(ctx context.Context)) {
	b.Helper()
	var cmd *core.Command[core.NoInput, core.NoOutput]
	_, err := origo.New(origo.Options[core.App]{Register: func(a *core.App) {
		cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			f(ctx)
			return core.NoOutput{}, nil
		})
	}})
	if err != nil {
		b.Fatal(err)
	}
	if _, err := cmd.Call(b.Context(), core.NoInput{}); err != nil {
		b.Fatal(err)
	}
}

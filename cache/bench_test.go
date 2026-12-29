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
			var cmd *core.Command[core.NoInput, core.NoOutput]
			_, err := origo.New(origo.Options[core.App]{Register: func(a *core.App) {
				cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
					b.ReportAllocs()
					for b.Loop() {
						if err := op(ctx); err != nil {
							return core.NoOutput{}, err
						}
					}
					return core.NoOutput{}, nil
				})
			}})
			if err != nil {
				b.Fatal(err)
			}
			if _, err := cmd.Call(b.Context(), core.NoInput{}); err != nil {
				b.Fatal(err)
			}
		})
	}
}

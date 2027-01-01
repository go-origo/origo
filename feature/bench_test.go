package feature_test

import (
	"context"
	"fmt"
	"strconv"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/feature"
)

// benchCall measures one call of an app with n flags, whose answers are in a MemoryStore.
func benchCall(b *testing.B, n int, f func(ctx context.Context, flags []feature.DefinitionOf[*User]) error) {
	b.Helper()
	flags := make([]feature.DefinitionOf[*User], n)
	var a *app
	feature.Without(func() {
		for i := range flags {
			flags[i] = feature.Define("flag-"+strconv.Itoa(i), func(context.Context, *User) (bool, error) { return true, nil })
		}
		a = newAppOn(b, feature.NewMemoryStore())
	})
	ctx := context.WithValue(b.Context(), bodyKey{}, func(ctx context.Context) { must(b, f(ctx, flags)) })
	call := func() {
		if _, err := a.cmd.Call(ctx, core.NoInput{}); err != nil {
			b.Fatal(err)
		}
	}
	call() // stores the answers
	b.ReportAllocs()
	for b.Loop() {
		call()
	}
}

func BenchmarkAll(b *testing.B) {
	user := &User{ID: 42}
	for _, n := range []int{10, 50, 200, 500} {
		b.Run(fmt.Sprintf("flags=%d", n), func(b *testing.B) {
			benchCall(b, n, func(ctx context.Context, flags []feature.DefinitionOf[*User]) error {
				_, err := feature.All(ctx, user, flags...)
				return err
			})
		})
	}
}

func BenchmarkLoad(b *testing.B) {
	users := make([]*User, 100)
	for i := range users {
		users[i] = &User{ID: int64(i + 1)}
	}
	b.Run("flags=50/scopes=100", func(b *testing.B) {
		benchCall(b, 50, func(ctx context.Context, flags []feature.DefinitionOf[*User]) error {
			return feature.Load(ctx, users, flags...)
		})
	})
}

// BenchmarkMemoryStore runs on 100,000 answers: 100 features for 1,000 scopes.
func BenchmarkMemoryStore(b *testing.B) {
	s, value := feature.NewMemoryStore(), []byte("true")
	for f := range 100 {
		for u := range 1000 {
			must(b, s.Set(b.Context(), "flag-"+strconv.Itoa(f), "User|"+strconv.Itoa(u), value))
		}
	}
	for _, bench := range []struct {
		name string
		run  func(ctx context.Context) error
	}{
		{"UpdateAll_100k", func(ctx context.Context) error { return s.UpdateAll(ctx, "flag-50", value) }},
		{"SetAndPurge_100k", func(ctx context.Context) error {
			if err := s.Set(ctx, "purged", "User|1", value); err != nil {
				return err
			}
			return s.Purge(ctx, "purged")
		}},
		{"Names_100k", func(ctx context.Context) error { _, err := s.Names(ctx); return err }},
	} {
		b.Run(bench.name, func(b *testing.B) {
			ctx := b.Context()
			b.ReportAllocs()
			for b.Loop() {
				must(b, bench.run(ctx))
			}
		})
	}
	b.Run("GetParallel_100k", func(b *testing.B) {
		features, scopes := make([]string, 10), []string{"User|42"}
		for i := range features {
			features[i] = "flag-" + strconv.Itoa(i*10)
		}
		ctx := b.Context()
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, err := s.Get(ctx, features, scopes); err != nil {
					b.Error(err)
				}
			}
		})
	})
}

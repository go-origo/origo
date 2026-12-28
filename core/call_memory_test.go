package core

import (
	"context"
	"sync"
	"testing"

	"github.com/go-origo/origo/internal/channel"
)

func TestCallMemory(t *testing.T) {
	type key struct{}
	count := func(ctx context.Context) int {
		n := CallMemory(channel.Key{}, ctx, key{}, func() any { return new(int) }).(*int)
		*n++
		return *n
	}

	app := New(App{}, &testChannel{name: "http"})
	inner := app.HTTP("GET /inner").Command(func(ctx context.Context, _ NoInput) (int, NoErrors) {
		return count(ctx), nil
	})
	outer := app.With(func(ctx context.Context, _ NoInput, next Next) NoErrors {
		count(ctx)
		return next(ctx)
	}).HTTP("GET /outer").Command(func(ctx context.Context, _ NoInput) ([3]int, NoErrors) {
		nested, err := inner.Call(ctx, NoInput{})
		if err != nil {
			return [3]int{}, err
		}
		fromChannel, err := inner.Info().Run(channel.Key{}, ctx, "http", channel.Request{})
		if err != nil {
			return [3]int{}, err
		}
		return [3]int{nested, fromChannel.(int), count(ctx)}, nil
	})
	racing := app.HTTP("GET /racing").Command(func(ctx context.Context, _ NoInput) (NoOutput, NoErrors) {
		found := make([]any, 8)
		var wg sync.WaitGroup
		for i := range found {
			wg.Go(func() { found[i] = CallMemory(channel.Key{}, ctx, key{}, func() any { return new(int) }) })
		}
		wg.Wait()
		for _, f := range found {
			if f != found[0] {
				t.Error("concurrent first uses got different values")
			}
		}
		return NoOutput{}, nil
	})
	requireBuild(t, app)

	// The middleware counted 1. The nested Call shares it, the call from a channel does not.
	want := [3]int{2, 1, 3}
	for range 2 { // and the next call starts again
		if got, err := outer.Call(t.Context(), NoInput{}); err != nil || got != want {
			t.Errorf("Call = %v, %v, want %v", got, err, want)
		}
		if got, err := outer.Info().Run(channel.Key{}, t.Context(), "http", channel.Request{}); err != nil || got != want {
			t.Errorf("Run = %v, %v, want %v", got, err, want)
		}
	}
	if _, err := racing.Call(t.Context(), NoInput{}); err != nil {
		t.Error(err)
	}
	if v := CallMemory(channel.Key{}, t.Context(), key{}, func() any { return 1 }); v != nil {
		t.Errorf("CallMemory outside a call = %v", v)
	}
}

package redis_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/cache/cachetest"
	"github.com/go-origo/origo/cache/redis"
	"github.com/go-origo/origo/core"
)

// testURL is the server of the integration tests, which skip without it.
func testURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("ORIGO_TEST_REDIS_URL")
	if url == "" {
		t.Skip("ORIGO_TEST_REDIS_URL is not set")
	}
	return url
}

func TestStore(t *testing.T) {
	url := testURL(t)
	cachetest.Run(t, func(t *testing.T) cache.Store {
		opts, err := goredis.ParseURL(url)
		if err != nil {
			t.Fatal("ORIGO_TEST_REDIS_URL is not valid")
		}
		client := goredis.NewClient(opts)
		t.Cleanup(func() { _ = client.Close() })
		return redis.NewStore(client)
	})
}

// instance starts an app on the driver, as one of several instances, and returns
// how to run a function inside it and how to stop it.
func instance(t *testing.T, url, prefix string) (run func(func(context.Context)), stop func() error, err error) {
	t.Helper()
	var f func(context.Context)
	var cmd *core.Command[core.NoInput, core.NoOutput]
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"CACHE_DRIVER": "redis", "CACHE_URL": url, "CACHE_PREFIX": prefix}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[cache.Config](cfg).Drivers = []cache.Driver{redis.Driver}
		},
		Routes: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				f(ctx)
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		return nil, nil, err
	}
	run = func(g func(context.Context)) {
		t.Helper()
		f = g
		if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
			t.Fatal(err)
		}
	}
	return run, func() error { return app.Close(context.Background()) }, nil
}

func TestInstancesShareTheCache(t *testing.T) {
	url, prefix := testURL(t), t.Name()+time.Now().Format(time.RFC3339Nano)+":"
	first, stopFirst, err := instance(t, url, prefix)
	if err != nil {
		t.Fatal(err)
	}
	second, stopSecond, err := instance(t, url, prefix)
	if err != nil {
		t.Fatal(err)
	}
	other, stopOther, err := instance(t, url, prefix+"other:")
	if err != nil {
		t.Fatal(err)
	}
	limit := cache.Limit{Max: 1, Per: time.Minute}
	first(func(ctx context.Context) {
		if err := cache.Put(ctx, "k", "v", time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := cache.Hit(ctx, "login", "ada", limit); err != nil {
			t.Error(err)
		}
		lock, err := cache.Lock(ctx, "import", time.Minute)
		if lock == nil || err != nil {
			t.Fatalf("Lock = %v, %v", lock, err)
		}
		second(func(ctx context.Context) {
			if v, ok, err := cache.Get[string](ctx, "k"); v != "v" || !ok || err != nil {
				t.Errorf("Get in another instance = %q, %v, %v", v, ok, err)
			}
			if err := cache.Hit(ctx, "login", "ada", limit); !errors.As(err, new(cache.TooManyAttempts)) {
				t.Errorf("Hit in another instance = %v, want the limit used up", err)
			}
			if l, err := cache.Lock(ctx, "import", time.Minute); l != nil || err != nil {
				t.Errorf("Lock in another instance = %v, %v, want it held", l, err)
			}
			if err := cache.Clear(ctx, "login", "ada"); err != nil {
				t.Error(err)
			}
		})
		other(func(ctx context.Context) {
			if _, ok, err := cache.Get[string](ctx, "k"); ok || err != nil {
				t.Errorf("Get with another prefix = %v, %v", ok, err)
			}
		})
		if err := cache.Hit(ctx, "login", "ada", limit); err != nil {
			t.Errorf("Hit after another instance cleared it = %v", err)
		}
		if err := lock.Release(ctx); err != nil {
			t.Error(err)
		}
		_ = cache.Forget(ctx, "k")
		_ = cache.Clear(ctx, "login", "ada")
	})
	for _, stop := range []func() error{stopFirst, stopSecond, stopOther} {
		if err := stop(); err != nil {
			t.Error(err)
		}
	}
}

// Every call on a busy key is counted, across instances, and none fails for it.
func TestHitUnderContention(t *testing.T) {
	url, prefix := testURL(t), t.Name()+time.Now().Format(time.RFC3339Nano)+":"
	limit := cache.Limit{Max: 500, Per: 24 * time.Hour}
	var passed, refused, failed atomic.Int64
	var wg sync.WaitGroup
	for range 2 {
		run, stop, err := instance(t, url, prefix)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stop() }()
		wg.Go(func() {
			run(func(ctx context.Context) {
				var calls sync.WaitGroup
				for range 400 {
					calls.Go(func() {
						switch err := cache.Hit(ctx, "global", "", limit); {
						case err == nil:
							passed.Add(1)
						case errors.As(err, new(cache.TooManyAttempts)):
							refused.Add(1)
						default:
							failed.Add(1)
						}
					})
				}
				calls.Wait()
			})
		})
	}
	start := time.Now()
	wg.Wait()
	t.Logf("800 calls in %s", time.Since(start))
	if passed.Load() != 500 || refused.Load() != 300 || failed.Load() != 0 {
		t.Errorf("passed %d, refused %d, failed %d, want 500, 300 and 0", passed.Load(), refused.Load(), failed.Load())
	}
}

// Starting an app never connects, so route:list and the like work without Redis;
// the first use does, and fails the call.
func TestServerDown(t *testing.T) {
	run, stop, err := instance(t, "redis://127.0.0.1:1/0", "")
	if err != nil {
		t.Fatalf("New without a server = %v, want it to start", err)
	}
	run(func(ctx context.Context) {
		if err := cache.Put(ctx, "k", 1, time.Minute); err == nil {
			t.Error("Put succeeded without a server")
		}
		if err := cache.Hit(ctx, "x", "", cache.Limit{Max: 1, Per: time.Minute}); err == nil || errors.As(err, new(cache.TooManyAttempts)) {
			t.Errorf("Hit = %v, want the connection error", err)
		}
	})
	if err := stop(); err != nil {
		t.Error(err)
	}
}

func TestInvalidURL(t *testing.T) {
	for _, url := range []string{"http://ada:s3cret@host", "redis://ada:s3cret@host:port", "redis://:s3cret@host/%zz", "s3cret"} {
		_, _, err := instance(t, url, "")
		if err == nil || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "CACHE_URL") {
			t.Errorf("New with an invalid URL = %v, want an error that names CACHE_URL and hides it", err)
		}
	}
}

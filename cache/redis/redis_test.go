package redis_test

import (
	"context"
	"errors"
	"net"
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
	"github.com/go-origo/origo/cron"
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
		Register: func(a *core.App) {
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

// hung returns the address of a server that accepts connections and never answers.
func hung(t *testing.T) string {
	t.Helper()
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }() // once the listener closes
		}
	}()
	return l.Addr().String()
}

// The documented setup: the app works on memory while Redis is down or hangs, but takes
// no lock.
func TestFailover(t *testing.T) {
	const timeouts = "/0?dial_timeout=1s&dialer_retries=1&read_timeout=1s"
	limit := cache.Limit{Max: 1, Per: time.Minute}
	for name, url := range map[string]string{
		"up":   os.Getenv("ORIGO_TEST_REDIS_URL"),
		"down": "redis://127.0.0.1:1" + timeouts,
		"hung": "redis://" + hung(t) + timeouts,
	} {
		t.Run(name, func(t *testing.T) {
			if url == "" {
				t.Skip("ORIGO_TEST_REDIS_URL is not set")
			}
			var cmd *core.Command[core.NoInput, core.NoOutput]
			app, err := origo.New(origo.Options[core.App]{
				Env: origo.NewEnv(map[string]string{
					"CACHE_DRIVER": "failover", "CACHE_FAILOVER": "redis,memory", "CACHE_URL": url,
					"CACHE_PREFIX": t.Name() + time.Now().Format(time.RFC3339Nano) + ":",
				}),
				Configure: func(cfg *origo.Config, _ *origo.Env) {
					origo.Section[cache.Config](cfg).Drivers = []cache.Driver{redis.Driver}
				},
				Register: func(a *core.App) {
					cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
						start := time.Now()
						if err := cache.Put(ctx, "k", 1, time.Minute); err != nil {
							t.Errorf("Put = %v", err)
						}
						if took := time.Since(start); took > 4*time.Second { // go-redis reads for 5s
							t.Errorf("Put took %s, want about the timeout of 1s", took)
						}
						if v, ok, err := cache.Get[int](ctx, "k"); v != 1 || !ok || err != nil {
							t.Errorf("Get = %d, %v, %v", v, ok, err)
						}
						if _, ok, err := cache.Use("memory").Get[int](ctx, "k"); ok != (name != "up") || err != nil {
							t.Errorf("the value is in memory: %v, %v", ok, err)
						}
						if err := cache.Hit(ctx, "login", "", limit); err != nil {
							t.Errorf("Hit = %v", err)
						}
						if err := cache.Hit(ctx, "login", "", limit); !errors.As(err, new(cache.TooManyAttempts)) {
							t.Errorf("second Hit = %v, want TooManyAttempts", err)
						}
						l, err := cache.Lock(ctx, "l", time.Minute)
						if (err != nil) != (name != "up") || (l == nil) != (err != nil) {
							t.Errorf("Lock = %v, %v", l, err)
						}
						if l != nil {
							_ = l.Release(ctx)
						}
						if err := errors.Join(cache.Clear(ctx, "login", ""), cache.Forget(ctx, "k")); err != nil {
							t.Error(err)
						}
						return core.NoOutput{}, nil
					})
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = app.Close(context.Background()) }()
			if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestInvalidURL(t *testing.T) {
	for _, url := range []string{"http://ada:s3cret@host", "redis://ada:s3cret@host:port", "redis://:s3cret@host/%zz", "s3cret"} {
		_, _, err := instance(t, url, "")
		if err == nil || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "CACHE_URL") {
			t.Errorf("New with an invalid URL = %v, want an error that names CACHE_URL and hides it", err)
		}
		// env:check does not open the store.
		if err := redis.Driver.Validate(url); err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("Validate = %v, want an error that hides the URL", err)
		}
	}
}

// Two instances schedule the same jobs: each interval gets one run, and a job that one
// instance runs is not started by the other.
func TestCronLocksAcrossInstances(t *testing.T) {
	url, prefix := testURL(t), t.Name()+time.Now().Format(time.RFC3339Nano)+":"
	job := &cronJob{entered: make(chan struct{}), leave: make(chan struct{})}
	start := func() *core.App {
		app, err := origo.New(origo.Options[core.App]{
			Env:    origo.NewEnv(map[string]string{"CACHE_DRIVER": "redis", "CACHE_URL": url, "CACHE_PREFIX": prefix}),
			Config: origo.Config{Channels: []core.Channel{cron.New(cron.Config{})}},
			Configure: func(cfg *origo.Config, _ *origo.Env) {
				origo.Section[cache.Config](cfg).Drivers = []cache.Driver{redis.Driver}
			},
			Register: func(a *core.App) {
				a.CRON("@every 300ms", cron.OnOneRunner()).Command(job.Count)
				a.CRON("@yearly", cron.WithoutOverlappingFor(time.Minute)).Command(job.Wait)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = app.Close(context.Background()) })
		return app
	}
	first, second := start(), start()

	running := make(chan error, 1)
	go func() { running <- cron.Trigger(t.Context(), first, first.Commands()[1]) }()
	<-job.entered
	if err := cron.Trigger(t.Context(), second, second.Commands()[1]); !errors.Is(err, cron.ErrJobRunning) {
		t.Errorf("Trigger on the other instance = %v, want ErrJobRunning", err)
	}
	close(job.leave)
	if err := <-running; err != nil {
		t.Fatal(err)
	}
	if err := cron.Trigger(t.Context(), second, second.Commands()[1]); err != nil {
		t.Errorf("Trigger after the run = %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, app := range []*core.App{first, second} {
		wg.Go(func() {
			if err := app.Exec(ctx); err != nil {
				t.Error(err)
			}
		})
		time.Sleep(100 * time.Millisecond)
	}
	wg.Wait()
	// 2s touch at most 8 intervals of 300ms; without the lock two instances run 12 times.
	if n := job.count.Load(); n < 1 || n > 8 {
		t.Fatalf("%d runs in 2s, want one every 300ms", n)
	}
}

type cronJob struct {
	count          atomic.Int32
	entered, leave chan struct{}
	once           sync.Once
}

func (j *cronJob) Count(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	j.count.Add(1)
	return core.NoOutput{}, nil
}

func (j *cronJob) Wait(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	j.once.Do(func() { close(j.entered) })
	<-j.leave
	return core.NoOutput{}, nil
}

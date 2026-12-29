package cache_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/cache/cachetest"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/commit"
)

// clock is a time tests move by hand.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock { return &clock{now: time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) travel(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// run builds an app and runs f inside a command, where cache reads its state.
func run(t *testing.T, env map[string]string, configure func(*cache.Config), f func(ctx context.Context)) error {
	t.Helper()
	var cmd *core.Command[core.NoInput, core.NoOutput]
	_, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(env),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			if configure != nil {
				configure(origo.Section[cache.Config](cfg))
			}
		},
		Register: func(app *core.App) {
			cmd = app.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				f(ctx)
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		return err
	}
	_, err = cmd.Call(t.Context(), core.NoInput{})
	return err
}

func withClock(t *testing.T, f func(ctx context.Context, c *clock)) {
	t.Helper()
	c := newClock()
	if err := run(t, nil, func(cfg *cache.Config) { cfg.Now = c.Now }, func(ctx context.Context) { f(ctx, c) }); err != nil {
		t.Fatal(err)
	}
}

type post struct {
	Title string        `json:"title"`
	Tags  []string      `json:"tags"`
	Read  time.Duration `json:"read"`
}

func TestValues(t *testing.T) {
	withClock(t, func(ctx context.Context, c *clock) {
		if _, ok, err := cache.Get[post](ctx, "p"); ok || err != nil {
			t.Fatalf("Get(missing) = %v, %v", ok, err)
		}
		in := post{Title: "a", Tags: []string{"x"}, Read: time.Minute}
		if err := cache.Put(ctx, "p", in, time.Minute); err != nil {
			t.Fatal(err)
		}
		in.Tags[0] = "changed"
		got, ok, err := cache.Get[post](ctx, "p")
		if !ok || err != nil || got.Title != "a" || got.Tags[0] != "x" || got.Read != time.Minute {
			t.Fatalf("Get = %+v, %v, %v: want a copy of what was stored", got, ok, err)
		}
		if _, ok, err := cache.Get[int](ctx, "p"); ok || err == nil || !strings.Contains(err.Error(), `"p"`) {
			t.Errorf("Get as another type = %v, %v: want an error naming the key", ok, err)
		}

		c.travel(time.Minute - 1)
		if _, ok, _ := cache.Get[post](ctx, "p"); !ok {
			t.Error("the value expired early")
		}
		if added, err := cache.Add(ctx, "p", post{}, time.Minute); added || err != nil {
			t.Errorf("Add(present) = %v, %v", added, err)
		}
		c.travel(1)
		if _, ok, _ := cache.Get[post](ctx, "p"); ok {
			t.Error("the value outlived its ttl")
		}
		if added, err := cache.Add(ctx, "p", post{Title: "b"}, cache.Forever); !added || err != nil {
			t.Errorf("Add(expired) = %v, %v", added, err)
		}
		c.travel(100 * 365 * 24 * time.Hour)
		if got, ok, _ := cache.Get[post](ctx, "p"); !ok || got.Title != "b" {
			t.Errorf("Forever value after a century = %+v, %v", got, ok)
		}
		if err := cache.Forget(ctx, "p"); err != nil {
			t.Fatal(err)
		}
		if _, ok, _ := cache.Get[post](ctx, "p"); ok {
			t.Error("Forget kept the value")
		}
	})
}

func TestIncrement(t *testing.T) {
	withClock(t, func(ctx context.Context, c *clock) {
		for i, want := range []int64{2, 4, 6} {
			if n, err := cache.Increment(ctx, "n", 2, time.Minute); n != want || err != nil {
				t.Fatalf("Increment %d = %d, %v, want %d", i, n, err, want)
			}
			c.travel(20 * time.Second)
		}
		// The ttl counts from the first call, not the last.
		if n, _ := cache.Increment(ctx, "n", -1, time.Minute); n != -1 {
			t.Errorf("Increment after the first ttl = %d, want a new counter", n)
		}
		if n, ok, err := cache.Get[int64](ctx, "n"); n != -1 || !ok || err != nil {
			t.Errorf("Get(counter) = %d, %v, %v", n, ok, err)
		}

		_ = cache.Put(ctx, "max", int64(1<<63-1), time.Minute)
		_ = cache.Put(ctx, "word", "x", time.Minute)
		for _, key := range []string{"max", "word"} {
			if _, err := cache.Increment(ctx, key, 1, time.Minute); !errors.Is(err, cache.ErrNotInteger) {
				t.Errorf("Increment(%s) = %v, want ErrNotInteger", key, err)
			}
		}
	})
}

func TestTTLMustBePositive(t *testing.T) {
	withClock(t, func(ctx context.Context, _ *clock) {
		for _, ttl := range []time.Duration{0, -time.Second} {
			_, addErr := cache.Add(ctx, "k", 1, ttl)
			_, incErr := cache.Increment(ctx, "k", 1, ttl)
			_, lockErr := cache.Lock(ctx, "k", ttl)
			_, remErr := cache.Remember(ctx, "k", ttl, func(context.Context) (int, error) {
				t.Error("Remember loaded with a bad ttl")
				return 0, nil
			})
			for name, err := range map[string]error{
				"Put": cache.Put(ctx, "k", 1, ttl), "Add": addErr, "Increment": incErr, "Lock": lockErr, "Remember": remErr,
			} {
				if err == nil || !strings.Contains(err.Error(), "ttl") {
					t.Errorf("%s(ttl %s) = %v, want an error", name, ttl, err)
				}
			}
		}
	})
}

func TestRemember(t *testing.T) {
	withClock(t, func(ctx context.Context, c *clock) {
		loads := 0
		load := func(context.Context) (post, error) {
			loads++
			return post{Title: "a"}, nil
		}
		for range 3 {
			if p, err := cache.Remember(ctx, "p", time.Minute, load); p.Title != "a" || err != nil {
				t.Fatalf("Remember = %+v, %v", p, err)
			}
		}
		if loads != 1 {
			t.Errorf("loads = %d, want 1", loads)
		}
		c.travel(time.Minute)
		_, _ = cache.Remember(ctx, "p", time.Minute, load)
		if loads != 2 {
			t.Errorf("loads after expiry = %d, want 2", loads)
		}

		// A deploy changed the type of a field: load again, don't fail until the ttl.
		type oldPost struct {
			Title int `json:"title"`
		}
		_ = cache.Put(ctx, "p", oldPost{Title: 1}, time.Minute)
		if p, err := cache.Remember(ctx, "p", time.Minute, load); p.Title != "a" || err != nil || loads != 3 {
			t.Errorf("Remember over an unreadable value = %+v, %v after %d loads", p, err, loads)
		}
		if p, ok, err := cache.Get[post](ctx, "p"); p.Title != "a" || !ok || err != nil {
			t.Errorf("Get after Remember = %+v, %v, %v: the unreadable value is still there", p, ok, err)
		}

		boom := errors.New("boom")
		if _, err := cache.Remember(ctx, "bad", time.Minute, func(context.Context) (int, error) { return 0, boom }); !errors.Is(err, boom) {
			t.Errorf("Remember(failing) = %v", err)
		}
		if n, err := cache.Remember(ctx, "bad", time.Minute, func(context.Context) (int, error) { return 7, nil }); n != 7 || err != nil {
			t.Errorf("Remember after a failure = %d, %v: the failure was stored", n, err)
		}

		// A nil result is a value: it is not loaded again.
		nils := 0
		for range 2 {
			p, err := cache.Remember(ctx, "nil", time.Minute, func(context.Context) (*post, error) { nils++; return nil, nil })
			if p != nil || err != nil {
				t.Errorf("Remember(nil) = %v, %v", p, err)
			}
		}
		if nils != 1 {
			t.Errorf("nil loads = %d, want 1", nils)
		}
	})
}

func TestRememberSharesOneLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		err := run(t, nil, nil, func(ctx context.Context) {
			var loads atomic.Int64
			var wg sync.WaitGroup
			for range 50 {
				wg.Go(func() {
					n, err := cache.Remember(ctx, "n", time.Hour, func(context.Context) ([]int, error) {
						loads.Add(1)
						time.Sleep(time.Second)
						return []int{1}, nil
					})
					if err != nil || len(n) != 1 || n[0] != 1 {
						t.Errorf("Remember = %v, %v", n, err)
						return
					}
					n[0]++ // races if callers share the slice
				})
			}
			wg.Wait()
			if loads.Load() != 1 {
				t.Errorf("loads = %d, want 1", loads.Load())
			}
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

// A caller that gives up, or panics, must not fail the ones waiting for its load.
func TestRememberSurvivesItsLeader(t *testing.T) {
	for _, mode := range []string{"canceled", "panic"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				err := run(t, nil, nil, func(ctx context.Context) {
					leader, cancel := context.WithCancel(ctx)
					defer cancel()
					var wg sync.WaitGroup
					wg.Go(func() {
						defer func() { _ = recover() }()
						_, err := cache.Remember(leader, "n", time.Hour, func(ctx context.Context) (int, error) {
							<-ctx.Done()
							if mode == "panic" {
								panic("boom")
							}
							return 0, ctx.Err()
						})
						if !errors.Is(err, context.Canceled) {
							t.Errorf("leader = %v", err)
						}
					})
					synctest.Wait()
					wg.Go(func() {
						if n, err := cache.Remember(ctx, "n", time.Hour, func(context.Context) (int, error) { return 7, nil }); n != 7 || err != nil {
							t.Errorf("waiter = %d, %v, want its own load", n, err)
						}
					})
					gone, giveUp := context.WithCancel(ctx)
					wg.Go(func() {
						if _, err := cache.Remember(gone, "n", time.Hour, func(context.Context) (int, error) { return 8, nil }); !errors.Is(err, context.Canceled) {
							t.Errorf("waiter that gave up = %v", err)
						}
					})
					synctest.Wait()
					giveUp()
					synctest.Wait()
					cancel()
					wg.Wait()
				})
				if err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestLock(t *testing.T) {
	withClock(t, func(ctx context.Context, c *clock) {
		first, err := cache.Lock(ctx, "import", time.Minute)
		if first == nil || err != nil {
			t.Fatalf("Lock = %v, %v", first, err)
		}
		if again, err := cache.Lock(ctx, "import", time.Minute); again != nil || err != nil {
			t.Errorf("Lock(held) = %v, %v, want nil", again, err)
		}
		if err := cache.Forget(ctx, "import"); err != nil {
			t.Fatal(err)
		}
		if again, _ := cache.Lock(ctx, "import", time.Minute); again != nil {
			t.Error("Forget dropped a lock")
		}

		c.travel(time.Minute)
		second, _ := cache.Lock(ctx, "import", time.Minute)
		if second == nil {
			t.Fatal("an expired lock is still held")
		}
		if err := first.Release(ctx); !errors.Is(err, cache.ErrLockLost) {
			t.Errorf("Release(expired) = %v, want ErrLockLost", err)
		}
		if third, _ := cache.Lock(ctx, "import", time.Minute); third != nil {
			t.Error("the first owner released the second one's lock")
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if err := second.Release(canceled); err != nil {
			t.Errorf("Release = %v", err)
		}
		if third, _ := cache.Lock(ctx, "import", time.Minute); third == nil {
			t.Error("a released lock is still held")
		}
	})
}

func TestLockHasOneWinner(t *testing.T) {
	withClock(t, func(ctx context.Context, _ *clock) {
		var won atomic.Int64
		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() {
				if l, _ := cache.Lock(ctx, "k", time.Minute); l != nil {
					won.Add(1)
				}
			})
		}
		wg.Wait()
		if won.Load() != 1 {
			t.Errorf("winners = %d, want 1", won.Load())
		}
	})
}

func TestLockRefreshAndWait(t *testing.T) {
	withClock(t, func(ctx context.Context, c *clock) {
		h, err := cache.Lock(ctx, "wait", time.Minute)
		if err != nil || h == nil {
			t.Fatalf("Lock = %v, %v", h, err)
		}
		c.travel(30 * time.Second)
		if err := h.Refresh(ctx, time.Minute); err != nil {
			t.Fatal(err)
		}
		c.travel(30 * time.Second)
		if got, err := cache.LockWait(ctx, "wait", time.Minute, time.Millisecond); got != nil || err != nil {
			t.Fatalf("LockWait = %v, %v", got, err)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := cache.LockWait(canceled, "wait", time.Minute, time.Second); !errors.Is(err, context.Canceled) {
			t.Fatalf("LockWait canceled = %v", err)
		}
		if _, err := cache.LockWait(ctx, "wait", time.Minute, -1); err == nil {
			t.Fatal("negative wait accepted")
		}
		c.travel(30 * time.Second)
		if err := h.Refresh(ctx, time.Minute); !errors.Is(err, cache.ErrLockLost) {
			t.Fatalf("Refresh expired = %v", err)
		}
		if got, err := cache.LockWait(ctx, "wait", time.Minute, time.Second); got == nil || err != nil {
			t.Fatalf("LockWait expired = %v, %v", got, err)
		}
	})
}

func TestRememberStale(t *testing.T) {
	withClock(t, func(ctx context.Context, c *clock) {
		var calls atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		load := func(context.Context) (int, error) {
			n := calls.Add(1)
			if n == 2 {
				close(started)
				<-release
			}
			return int(n), nil
		}
		for _, d := range []time.Duration{0, -1} {
			if _, err := cache.RememberStale(ctx, "a", d, time.Minute, load); err == nil {
				t.Fatal("invalid fresh accepted")
			}
			if _, err := cache.RememberStale(ctx, "a", time.Minute, d, load); err == nil {
				t.Fatal("invalid stale accepted")
			}
		}
		for range 2 {
			v, err := cache.RememberStale(ctx, "a", time.Minute, time.Minute, load)
			if v != 1 || err != nil {
				t.Fatalf("fresh = %d, %v", v, err)
			}
		}
		c.travel(time.Minute)
		v, err := cache.RememberStale(ctx, "a", time.Minute, time.Minute, load)
		if v != 1 || err != nil {
			t.Fatalf("stale = %d, %v", v, err)
		}
		<-started
		var wg sync.WaitGroup
		for range 30 {
			wg.Go(func() {
				v, err := cache.RememberStale(ctx, "a", time.Minute, time.Minute, load)
				if v != 1 || err != nil {
					t.Errorf("concurrent stale = %d, %v", v, err)
				}
			})
		}
		wg.Wait()
		if calls.Load() != 2 {
			t.Fatalf("loads = %d", calls.Load())
		}
		close(release)
		deadline := time.Now().Add(time.Second)
		for {
			v, err = cache.RememberStale(ctx, "a", time.Minute, time.Minute, load)
			if v == 2 && err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("refresh = %d, %v", v, err)
			}
			time.Sleep(time.Millisecond)
		}
	})
}

// refreshedStore runs afterGet once, between a read and what its caller does with it.
type refreshedStore struct {
	cache.Store
	afterGet func()
}

func (s *refreshedStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	raw, ok, err := s.Store.Get(ctx, key)
	if f := s.afterGet; f != nil {
		s.afterGet = nil
		f()
	}
	return raw, ok, err
}

// A caller that read the stale value before a refresh finished must not start another.
func TestRememberStaleRefreshesOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &refreshedStore{Store: cache.NewMemory(nil)}
		err := run(t, nil, func(cfg *cache.Config) { cfg.Store = store }, func(ctx context.Context) {
			var loads atomic.Int32
			remember := func(want int32) {
				t.Helper()
				v, err := cache.RememberStale(ctx, "a", time.Minute, time.Minute, func(context.Context) (int32, error) {
					return loads.Add(1), nil
				})
				if v != want || err != nil {
					t.Errorf("RememberStale = %d, %v, want %d", v, err, want)
				}
				synctest.Wait()
			}
			remember(1)
			time.Sleep(time.Minute)
			store.afterGet = func() { remember(1) }
			remember(1)
			remember(2)
			if loads.Load() != 2 {
				t.Errorf("loads = %d, want 2", loads.Load())
			}
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestRememberStaleStopAndError(t *testing.T) {
	c := newClock()
	started := make(chan struct{})
	finished := make(chan struct{})
	var calls atomic.Int32
	var cmd *core.Command[core.NoInput, core.NoOutput]
	app, err := origo.New(origo.Options[core.App]{
		Configure: func(cfg *origo.Config, _ *origo.Env) { origo.Section[cache.Config](cfg).Now = c.Now },
		Register: func(app *core.App) {
			cmd = app.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				v, err := cache.RememberStale(ctx, "stop", time.Minute, time.Minute, func(ctx context.Context) (int, error) {
					if calls.Add(1) == 1 {
						return 7, nil
					}
					close(started)
					<-ctx.Done()
					defer close(finished)
					return 0, ctx.Err()
				})
				if err != nil || v != 7 {
					t.Errorf("value = %d, %v", v, err)
				}
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
	c.travel(time.Minute)
	if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
	<-started
	if err := app.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
	default:
		t.Fatal("Close returned before refresh finished")
	}
}

func TestRememberStaleRefreshError(t *testing.T) {
	withClock(t, func(ctx context.Context, c *clock) {
		var calls atomic.Int32
		failed := make(chan struct{})
		load := func(context.Context) (int, error) {
			if calls.Add(1) == 1 {
				return 7, nil
			}
			select {
			case <-failed:
			default:
				close(failed)
			}
			return 0, errors.New("failed")
		}
		if _, err := cache.RememberStale(ctx, "error", time.Minute, time.Minute, load); err != nil {
			t.Fatal(err)
		}
		c.travel(time.Minute)
		if v, err := cache.RememberStale(ctx, "error", time.Minute, time.Minute, load); v != 7 || err != nil {
			t.Fatalf("stale = %d, %v", v, err)
		}
		<-failed
		if v, err := cache.RememberStale(ctx, "error", time.Minute, time.Minute, load); v != 7 || err != nil {
			t.Fatalf("after error = %d, %v", v, err)
		}
	})
}

func TestConfiguration(t *testing.T) {
	err := run(t, map[string]string{"CACHE_DRIVER": "redis"}, nil, func(context.Context) {})
	if err == nil || !strings.Contains(err.Error(), "CACHE_DRIVER") {
		t.Errorf("unknown driver = %v, want a startup error", err)
	}
	if _, _, err := cache.Get[int](context.Background(), "k"); err == nil {
		t.Error("Get outside an invocation succeeded")
	}

	open := func(string) (cache.Store, error) { return nil, errors.New("no such host") }
	for _, tc := range []struct {
		url, want string
		drivers   []cache.Driver
	}{
		{"redis://x", `_ "github.com/go-origo/origo/cache/redis"`, nil},
		{"redis://x", "one of memory, discard, failover, other", []cache.Driver{{Name: "other", Open: open}}},
		{"", "CACHE_URL is not set", []cache.Driver{{Name: "redis", Open: open}}},
		{"redis://x", "CACHE_URL: no such host", []cache.Driver{{Name: "redis", Open: open}}},
	} {
		env := map[string]string{"CACHE_DRIVER": "redis"}
		if tc.url != "" {
			env["CACHE_URL"] = tc.url
		}
		err := run(t, env, func(c *cache.Config) { c.Drivers = tc.drivers }, func(context.Context) {})
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "redis://x") {
			t.Errorf("drivers %v = %v, want an error with %q and no URL", tc.drivers, err, tc.want)
		}
	}

	// Each app has a memory store of its own.
	for range 2 {
		if err := run(t, nil, nil, func(ctx context.Context) {
			if added, err := cache.Add(ctx, "k", 1, cache.Forever); !added || err != nil {
				t.Errorf("Add in a new app = %v, %v", added, err)
			}
		}); err != nil {
			t.Error(err)
		}
	}
}

// Without Config.Now, expiry and limits follow the app's clock.
func TestAppClock(t *testing.T) {
	c := newClock()
	var cmd *core.Command[core.NoInput, core.NoOutput]
	var f func(ctx context.Context)
	_, err := origo.New(origo.Options[core.App]{
		Configure: func(cfg *origo.Config, _ *origo.Env) { cfg.Clock = c.Now },
		Register: func(app *core.App) {
			cmd = app.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				f(ctx)
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(body func(ctx context.Context)) {
		f = body
		if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
			t.Fatal(err)
		}
	}
	limit := cache.Limit{Max: 1, Per: time.Hour}
	call(func(ctx context.Context) {
		if err := cache.Put(ctx, "k", 1, time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := cache.Hit(ctx, "l", "k", limit); err != nil {
			t.Fatal(err)
		}
		if err := cache.Hit(ctx, "l", "k", limit); err == nil {
			t.Error("second Hit passed")
		}
	})
	c.travel(time.Hour)
	call(func(ctx context.Context) {
		if _, ok, _ := cache.Get[int](ctx, "k"); ok {
			t.Error("value outlived the app clock")
		}
		if err := cache.Hit(ctx, "l", "k", limit); err != nil {
			t.Errorf("Hit after the app clock moved an hour = %v", err)
		}
	})
}

func TestMemoryContract(t *testing.T) {
	cachetest.Run(t, func(*testing.T) cache.Store { return cache.NewMemory(time.Now) })
}

// closer is a store that a driver opens and the app closes.
type closer struct {
	cache.Store
	closed int
}

func (c *closer) Close() error { c.closed++; return nil }

func TestDriverLifecycle(t *testing.T) {
	for _, byDriver := range []bool{true, false} {
		store := &closer{Store: cache.NewMemory(time.Now)}
		var opened string
		app, err := origo.New(origo.Options[core.App]{
			Env: origo.NewEnv(map[string]string{"CACHE_DRIVER": "mine", "CACHE_URL": "mine://x"}),
			Configure: func(cfg *origo.Config, _ *origo.Env) {
				c := origo.Section[cache.Config](cfg)
				if !byDriver {
					c.Store = store
				}
				c.Drivers = []cache.Driver{{Name: "mine", Open: func(url string) (cache.Store, error) { opened = url; return store, nil }}}
			},
			Register: func(*core.App) {},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := app.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		if byDriver && (opened != "mine://x" || store.closed != 1) {
			t.Errorf("opened %q, closed %d times, want the URL and once", opened, store.closed)
		}
		if !byDriver && (opened != "" || store.closed != 0) {
			t.Errorf("Config.Store: opened %q, closed %d times, want neither", opened, store.closed)
		}
	}
}

// downStore fails every call and records the keys it was asked for.
type downStore struct {
	cache.Store
	err  error
	keys []string
}

func (s *downStore) fail(key string) error { s.keys = append(s.keys, key); return s.err }

func (s *downStore) Get(_ context.Context, key string) ([]byte, bool, error) {
	return nil, false, s.fail(key)
}

func (s *downStore) CompareAndSwap(_ context.Context, key string, _, _ []byte, _ time.Duration) (bool, error) {
	return false, s.fail(key)
}

func TestCustomStore(t *testing.T) {
	store := &downStore{err: errors.New("store down")}
	err := run(t, map[string]string{"CACHE_PREFIX": "blog:"}, func(c *cache.Config) { c.Store = store }, func(ctx context.Context) {
		_, _, getErr := cache.Get[int](ctx, "k")
		_, remErr := cache.Remember(ctx, "k", time.Minute, func(context.Context) (int, error) { return 1, nil })
		_, lockErr := cache.Lock(ctx, "k", time.Minute)
		hitErr := cache.Hit(ctx, "login", "k", cache.Limit{Max: 1, Per: time.Minute})
		for name, err := range map[string]error{"Get": getErr, "Remember": remErr, "Lock": lockErr, "Hit": hitErr} {
			if !errors.Is(err, store.err) {
				t.Errorf("%s = %v, want the store's error", name, err)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `blog:value:k blog:value:k blog:lock:k blog:limit:"login":k`
	if got := strings.Join(store.keys, " "); got != want {
		t.Errorf("keys = %s, want %s", got, want)
	}
}

// inTx is ctx in a database transaction, as commit.From sees it.
func inTx(ctx context.Context) context.Context {
	return commit.With(ctx, struct{ commit.Binding }{})
}

// On a database with one writer, the call that loads can wait for the transaction of
// the call that would wait for it.
func TestTransactionLoadsByItself(t *testing.T) {
	type remember func(ctx context.Context, load func(context.Context) (int, error)) (int, error)
	for name, call := range map[string]remember{
		"Remember": func(ctx context.Context, load func(context.Context) (int, error)) (int, error) {
			return cache.Remember(ctx, "k", time.Minute, load)
		},
		"RememberStale": func(ctx context.Context, load func(context.Context) (int, error)) (int, error) {
			return cache.RememberStale(ctx, "k", time.Minute, time.Minute, load)
		},
	} {
		t.Run(name, func(t *testing.T) {
			withClock(t, func(ctx context.Context, _ *clock) {
				loading, done := make(chan struct{}), make(chan struct{})
				var wg sync.WaitGroup
				wg.Go(func() {
					if v, err := call(ctx, func(context.Context) (int, error) { close(loading); <-done; return 1, nil }); v != 1 || err != nil {
						t.Errorf("outside = %d, %v", v, err)
					}
				})
				<-loading
				if v, err := call(inTx(ctx), func(context.Context) (int, error) { return 2, nil }); v != 2 || err != nil {
					t.Errorf("in the transaction = %d, %v", v, err)
				}
				failed := errors.New("failed")
				if _, err := call(inTx(ctx), func(context.Context) (int, error) { return 0, failed }); err != nil {
					t.Errorf("the value is stored, but the call loaded: %v", err)
				}
				close(done)
				wg.Wait()
			})
		})
	}
}

func TestRememberStaleRefreshesOutsideTheTransaction(t *testing.T) {
	withClock(t, func(ctx context.Context, c *clock) {
		refreshed := make(chan bool, 1)
		load := func(ctx context.Context) (int, error) { refreshed <- commit.From(ctx) == nil; return 1, nil }
		for i, want := range []bool{false, true} {
			if _, err := cache.RememberStale(inTx(ctx), "k", time.Minute, time.Hour, load); err != nil {
				t.Fatal(err)
			}
			if got := <-refreshed; got != want {
				t.Errorf("load %d ran outside the transaction: %v, want %v", i, got, want)
			}
			c.travel(2 * time.Minute)
		}
	})
}

package cache_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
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
	"github.com/go-origo/origo/internal/runlock"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

// flaky is a memory store that fails every call while it is down, and counts them.
type flaky struct {
	cache.Store
	down  atomic.Bool
	calls atomic.Int64
}

var errRefused = errors.New("connection refused")

func newFlaky() *flaky { return &flaky{Store: cache.NewMemory(nil)} }

func (s *flaky) check() error {
	s.calls.Add(1)
	if s.down.Load() {
		return errRefused
	}
	return nil
}

func (s *flaky) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := s.check(); err != nil {
		return nil, false, err
	}
	return s.Store.Get(ctx, key)
}

func (s *flaky) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if err := s.check(); err != nil {
		return err
	}
	return s.Store.Put(ctx, key, value, ttl)
}

func (s *flaky) CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	if err := s.check(); err != nil {
		return false, err
	}
	return s.Store.CompareAndSwap(ctx, key, old, value, ttl)
}

func (s *flaky) Increment(ctx context.Context, key string, by int64, ttl time.Duration) (int64, error) {
	if err := s.check(); err != nil {
		return 0, err
	}
	return s.Store.Increment(ctx, key, by, ttl)
}

func (s *flaky) Forget(ctx context.Context, key string) error {
	if err := s.check(); err != nil {
		return err
	}
	return s.Store.Forget(ctx, key)
}

func (s *flaky) ForgetIf(ctx context.Context, key string, value []byte) (bool, error) {
	if err := s.check(); err != nil {
		return false, err
	}
	return s.Store.ForgetIf(ctx, key, value)
}

// logs returns what the default logger writes during the test.
func logs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&b, nil)))
	return &b
}

// chain configures a failover over first and a second store, both also named ones.
func chain(first, second cache.Store) func(*cache.Config) {
	return func(c *cache.Config) {
		c.Driver, c.Failover = cache.Failover, []string{"first", "second"}
		c.Stores = map[string]cache.StoreConfig{"first": {Store: first}, "second": {Store: second}}
	}
}

func TestFailoverContract(t *testing.T) {
	logs(t)
	t.Run("Healthy", func(t *testing.T) {
		cachetest.Run(t, func(*testing.T) cache.Store {
			return cache.NewFailover(cache.NewMemory(nil), cache.NewMemory(nil))
		})
	})
	t.Run("FirstDown", func(t *testing.T) {
		cachetest.Run(t, func(*testing.T) cache.Store {
			first := newFlaky()
			first.down.Store(true)
			return cache.NewFailover(first, cache.NewMemory(nil))
		})
	})
}

func TestNamedStoreContract(t *testing.T) {
	driver := cache.Driver{Name: "mine", Open: func(string) (cache.Store, error) { return cache.NewMemory(nil), nil }}
	env := map[string]string{"CACHE_STORES": "reports", "CACHE_REPORTS_DRIVER": "mine", "CACHE_REPORTS_URL": "mine://x"}
	if err := run(t, env, func(c *cache.Config) { c.Drivers = []cache.Driver{driver} }, func(ctx context.Context) {
		cachetest.Run(t, func(t *testing.T) cache.Store {
			s, err := cache.StoreOf(ctx, "reports")
			if err != nil {
				t.Fatal(err)
			}
			return s
		})
	}); err != nil {
		t.Fatal(err)
	}
}

func TestFailover(t *testing.T) {
	out := logs(t)
	synctest.Test(t, func(t *testing.T) {
		first, second := newFlaky(), newFlaky()
		if err := run(t, nil, chain(first, second), func(ctx context.Context) {
			if err := cache.Put(ctx, "old", 1, time.Hour); err != nil {
				t.Fatal(err)
			}
			first.down.Store(true)
			first.calls.Store(0)
			if err := cache.Put(ctx, "k", 2, time.Hour); err != nil {
				t.Fatalf("Put while the first store is down = %v", err)
			}
			if v, ok, err := cache.Get[int](ctx, "k"); v != 2 || !ok || err != nil {
				t.Errorf("Get = %d, %v, %v, want the value of the second store", v, ok, err)
			}
			if _, ok, err := cache.Get[int](ctx, "old"); ok || err != nil {
				t.Errorf("Get of a value of the first store = %v, %v, want a miss", ok, err)
			}
			if n := first.calls.Load(); n != 1 {
				t.Errorf("the first store got %d calls during its rest, want 1", n)
			}

			time.Sleep(10*time.Second - 1)
			_, _, _ = cache.Get[int](ctx, "k")
			if n := first.calls.Load(); n != 1 {
				t.Errorf("the first store was tried %d times before its rest ended", n)
			}
			time.Sleep(time.Nanosecond)
			_, _, _ = cache.Get[int](ctx, "k") // tries it, and it rests again
			_, _, _ = cache.Get[int](ctx, "k")
			if n := first.calls.Load(); n != 2 {
				t.Errorf("the first store got %d calls after its rest, want 1 more", n)
			}

			first.down.Store(false)
			time.Sleep(10 * time.Second)
			if v, ok, err := cache.Get[int](ctx, "old"); v != 1 || !ok || err != nil {
				t.Errorf("Get after the recovery = %d, %v, %v, want the old value of the first store", v, ok, err)
			}
			if _, ok, _ := cache.Get[int](ctx, "k"); ok {
				t.Error("the value of the second store was copied to the first")
			}
			if v, ok, _ := cache.Use("second").Get[int](ctx, "k"); v != 2 || !ok {
				t.Errorf("Use(second) = %d, %v, want what the failover stored there", v, ok)
			}
		}); err != nil {
			t.Fatal(err)
		}
	})
	if got := out.String(); strings.Count(got, "level=WARN") != 1 || strings.Count(got, "works again") != 1 || !strings.Contains(got, "store=first") || !strings.Contains(got, "connection refused") {
		t.Errorf("want one line per change of state, got:\n%s", got)
	}
}

func TestFailoverAlwaysTriesTheLastStore(t *testing.T) {
	logs(t)
	first, second := newFlaky(), newFlaky()
	first.down.Store(true)
	second.down.Store(true)
	if err := run(t, nil, chain(first, second), func(ctx context.Context) {
		for range 2 {
			if err := cache.Put(ctx, "k", 1, time.Hour); !errors.Is(err, errRefused) || !strings.Contains(err.Error(), "store second") {
				t.Errorf("Put with every store down = %v, want the error of the last one", err)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	if a, b := first.calls.Load(), second.calls.Load(); a != 1 || b != 2 {
		t.Errorf("the stores got %d and %d calls, want 1 and 2", a, b)
	}
}

func TestFailoverUnderConcurrency(t *testing.T) {
	out := logs(t)
	first, second := newFlaky(), newFlaky()
	if err := run(t, nil, chain(first, second), func(ctx context.Context) {
		var wg sync.WaitGroup
		for i := range 200 {
			wg.Go(func() {
				if i == 50 {
					first.down.Store(true)
				}
				if _, err := cache.Increment(ctx, "n", 1, time.Hour); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if _, _, err := cache.Get[int](ctx, "n"); err != nil {
			t.Error(err)
		}
		a, _, _ := first.Store.Get(ctx, "value:n")
		b, _, _ := second.Store.Get(ctx, "value:n")
		if len(b) == 0 {
			t.Errorf("counts are %q and %q, want some in the second store", a, b)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "store=first") || strings.Contains(out.String(), "store=second") {
		t.Errorf("logged:\n%s", out.String())
	}
}

// hung is a store whose answer comes only as its own timeout, once the caller has gone.
type hung struct {
	cache.Store
	gone context.CancelFunc
}

func (h hung) Get(context.Context, string) ([]byte, bool, error) {
	h.gone()
	return nil, false, &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}
}

// Clients that give up before the timeout of a store do not keep the failover from starting.
func TestFailoverAfterClientsGaveUp(t *testing.T) {
	out := logs(t)
	var gone context.CancelFunc
	first := hung{cache.NewMemory(nil), func() { gone() }}
	if err := run(t, nil, chain(first, cache.NewMemory(nil)), func(ctx context.Context) {
		var client context.Context
		client, gone = context.WithCancel(ctx)
		if _, _, err := cache.Get[string](client, "word"); err == nil {
			t.Error("Get from a store that hung: no error")
		}
		if _, _, err := cache.Get[string](ctx, "word"); err != nil {
			t.Errorf("the next Get = %v, want the second store", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "store=first") {
		t.Errorf("logged:\n%s", out.String())
	}
}

// What says nothing about the health of a store never moves a call to the next one.
func TestFailoverStaysOnAWorkingStore(t *testing.T) {
	out := logs(t)
	full := func(c *cache.Config) {
		c.Driver, c.Failover = cache.Failover, []string{"first", "second"}
		c.Stores = map[string]cache.StoreConfig{"first": {Driver: cache.Memory, MaxEntries: 1}, "second": {Driver: cache.Memory}}
	}
	if err := run(t, nil, full, func(ctx context.Context) {
		limit := cache.Limit{Max: 1, Per: time.Hour}
		if err := cache.Hit(ctx, "login", "ada", limit); err != nil {
			t.Fatal(err)
		}
		if err := cache.Hit(ctx, "login", "bob", limit); !errors.Is(err, cache.ErrFull) {
			t.Errorf("Hit in a full store = %v, want ErrFull", err)
		}
		if err := cache.Hit(ctx, "login", "ada", limit); !errors.As(err, new(cache.TooManyAttempts)) {
			t.Errorf("Hit over the limit = %v, want TooManyAttempts", err)
		}
	}); err != nil {
		t.Fatal(err)
	}

	first, second := newFlaky(), newFlaky()
	if err := run(t, nil, chain(first, second), func(ctx context.Context) {
		_ = cache.Put(ctx, "word", "x", time.Hour)
		if _, err := cache.Increment(ctx, "word", 1, time.Hour); !errors.Is(err, cache.ErrNotInteger) {
			t.Errorf("Increment of a word = %v, want ErrNotInteger", err)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		first.down.Store(true)
		if _, _, err := cache.Get[string](canceled, "word"); !errors.Is(err, errRefused) {
			t.Errorf("Get with a canceled ctx = %v, want the error of the first store", err)
		}
		first.down.Store(false)
		if v, ok, err := cache.Get[string](ctx, "word"); v != "x" || !ok || err != nil {
			t.Errorf("Get = %q, %v, %v, want the first store still in use", v, ok, err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if n := second.calls.Load(); n != 0 || out.Len() > 0 {
		t.Errorf("the second store got %d calls, logs:\n%s", n, out.String())
	}
}

func TestFailoverLocksStayOnTheFirstStore(t *testing.T) {
	logs(t)
	first, second := newFlaky(), newFlaky()
	if err := run(t, map[string]string{"CACHE_PREFIX": "blog:"}, chain(first, second), func(ctx context.Context) {
		held, err := cache.Lock(ctx, "import", time.Hour)
		if held == nil || err != nil {
			t.Fatalf("Lock = %v, %v", held, err)
		}
		if _, ok, _ := first.Store.Get(ctx, "blog:lock:import"); !ok {
			t.Error("the lock is not in the first store, under its prefix")
		}
		if other, err := cache.Use("first").Lock(ctx, "import", time.Hour); other != nil || err != nil {
			t.Errorf("Lock on the first store itself = %v, %v, want it held", other, err)
		}
		first.down.Store(true)
		_ = cache.Put(ctx, "k", 1, time.Hour) // the failover moves on
		if l, err := cache.Lock(ctx, "import", time.Hour); l != nil || !errors.Is(err, errRefused) {
			t.Errorf("Lock while the first store is down = %v, %v, want its error", l, err)
		}
		if held, err := runlock.IsHeld(ctx, "import"); held || !errors.Is(err, errRefused) {
			t.Errorf("runlock.IsHeld while the first store is down = %v, %v, want its error", held, err)
		}
		if cleared, err := runlock.Clear(ctx, "import"); cleared || !errors.Is(err, errRefused) {
			t.Errorf("runlock.Clear while the first store is down = %v, %v, want its error", cleared, err)
		}
		if err := held.Release(ctx); !errors.Is(err, errRefused) {
			t.Errorf("Release while the first store is down = %v, want its error", err)
		}
		if _, ok, _ := second.Store.Get(ctx, "blog:lock:import"); ok {
			t.Error("a lock moved to the second store")
		}
		first.down.Store(false)
		if err := held.Release(ctx); err != nil {
			t.Error(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

// quotaStore counts limits by itself, as Redis does.
type quotaStore struct {
	*flaky
	taken atomic.Int64
}

func (s *quotaStore) Take(ctx context.Context, key string, limits []cache.Limit) (time.Duration, error) {
	status, err := s.TakeStatus(ctx, key, limits)
	return status.Wait, err
}

func (s *quotaStore) TakeStatus(_ context.Context, _ string, limits []cache.Limit) (cache.LimitStatus, error) {
	if err := s.check(); err != nil {
		return cache.LimitStatus{}, err
	}
	if s.taken.Add(1) > int64(limits[0].Max) {
		return cache.LimitStatus{Limit: limits[0], Wait: time.Minute}, nil
	}
	return cache.LimitStatus{Limit: limits[0]}, nil
}

func TestFailoverLimits(t *testing.T) {
	logs(t)
	first := &quotaStore{flaky: newFlaky()}
	if err := run(t, nil, chain(first, newFlaky()), func(ctx context.Context) {
		limit := cache.Limit{Max: 1, Per: time.Hour}
		hit := func() error { return cache.Hit(ctx, "login", "ada", limit) }
		for _, down := range []bool{false, true} { // the count starts again in the second store
			first.down.Store(down)
			if err := hit(); err != nil {
				t.Errorf("down %v: Hit = %v", down, err)
			}
			if err := hit(); !errors.As(err, new(cache.TooManyAttempts)) {
				t.Errorf("down %v: second Hit = %v, want TooManyAttempts", down, err)
			}
		}
		if err := cache.Clear(ctx, "login", "ada"); err != nil {
			t.Error(err)
		}
		if err := hit(); err != nil {
			t.Errorf("Hit after Clear = %v", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if first.taken.Load() != 2 {
		t.Errorf("the first store counted %d calls by itself, want 2", first.taken.Load())
	}
}

// uncountable is a store that can't count a limit, as cache/database in a transaction of SQLite.
type uncountable struct{ cache.Store }

var errUncountable = errors.New("call cache.Hit before the transaction")

func (uncountable) CheckLimit(context.Context) error { return errUncountable }

// The next store must not count a limit that the first one refuses, and a store that only
// takes over later refuses it from the start.
func TestFailoverRefusesLimits(t *testing.T) {
	no, ok := uncountable{cache.NewMemory(nil)}, cache.NewMemory(nil)
	for name, configure := range map[string]func(*cache.Config){"first": chain(no, ok), "second": chain(ok, no)} {
		if err := run(t, nil, configure, func(ctx context.Context) {
			if err := cache.Hit(ctx, "login", "ada", cache.Limit{Max: 1, Per: time.Minute}); !errors.Is(err, errUncountable) {
				t.Errorf("%s: Hit = %v, want the refusal", name, err)
			}
			if err := cache.Put(ctx, "k", 1, time.Minute); err != nil {
				t.Errorf("%s: Put = %v", name, err)
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// The app says once that nothing limits logins, except where a developer runs it.
func TestDiscardWarns(t *testing.T) {
	for env, want := range map[string]int{"": 1, "production": 1, "local": 0, "testing": 0} {
		out := logs(t)
		if err := run(t, map[string]string{"CACHE_DRIVER": "discard", "APP_ENV": env}, nil, func(ctx context.Context) {
			for range 2 {
				if err := cache.Put(ctx, "k", 1, time.Hour); err != nil {
					t.Error(err)
				}
			}
		}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(out.String(), "CACHE_DRIVER is discard"); got != want {
			t.Errorf("APP_ENV=%q: %d warnings, want %d:\n%s", env, got, want, out.String())
		}
	}
}

func TestDiscard(t *testing.T) {
	if err := run(t, map[string]string{"CACHE_DRIVER": "discard"}, nil, func(ctx context.Context) {
		if err := cache.Put(ctx, "k", 1, time.Hour); err != nil {
			t.Error(err)
		}
		if _, ok, err := cache.Get[int](ctx, "k"); ok || err != nil {
			t.Errorf("Get = %v, %v, want a miss", ok, err)
		}
		var loads atomic.Int64
		both := make(chan struct{})
		load := func(context.Context) (int, error) {
			if loads.Add(1) == 2 {
				close(both)
			}
			<-both // a shared load would wait forever
			return 7, nil
		}
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				if v, err := cache.Remember(ctx, "r", time.Hour, load); v != 7 || err != nil {
					t.Errorf("Remember = %d, %v", v, err)
				}
			})
		}
		wg.Wait()
		if v, err := cache.RememberStale(ctx, "r", time.Hour, time.Hour, load); v != 7 || err != nil || loads.Load() != 3 {
			t.Errorf("RememberStale = %d, %v after %d loads, want 3", v, err, loads.Load())
		}
		for range 2 {
			if n, err := cache.Increment(ctx, "n", 5, time.Hour); n != 5 || err != nil {
				t.Errorf("Increment = %d, %v, want 5 each time", n, err)
			}
			if ok, err := cache.Add(ctx, "a", 1, time.Hour); !ok || err != nil {
				t.Errorf("Add = %v, %v", ok, err)
			}
			if err := cache.Hit(ctx, "login", "", cache.Limit{Max: 1, Per: time.Hour}); err != nil {
				t.Errorf("Hit = %v", err)
			}
			l, err := cache.Lock(ctx, "l", time.Hour)
			if l == nil || err != nil {
				t.Fatalf("Lock = %v, %v", l, err)
			}
			if err := errors.Join(l.Refresh(ctx, time.Hour), l.Release(ctx)); err != nil {
				t.Error(err)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
}

// Every function of the package has the same method on a named store, which shares
// nothing with the default one.
func TestUse(t *testing.T) {
	env := map[string]string{"CACHE_STORES": "reports", "CACHE_REPORTS_DRIVER": "memory"}
	if err := run(t, env, nil, func(ctx context.Context) {
		reports, limit := cache.Use("reports"), cache.Limit{Max: 1, Per: time.Hour}
		one := func(context.Context) (int, error) { return 1, nil }
		if err := reports.Put(ctx, "k", 1, time.Hour); err != nil {
			t.Error(err)
		}
		if v, ok, err := reports.Get[int](ctx, "k"); v != 1 || !ok || err != nil {
			t.Errorf("Get = %d, %v, %v", v, ok, err)
		}
		if ok, err := reports.Add(ctx, "k", 2, time.Hour); ok || err != nil {
			t.Errorf("Add = %v, %v", ok, err)
		}
		if n, err := reports.Increment(ctx, "k", 1, time.Hour); n != 2 || err != nil {
			t.Errorf("Increment = %d, %v", n, err)
		}
		if v, err := reports.Remember(ctx, "k", time.Hour, one); v != 2 || err != nil {
			t.Errorf("Remember = %d, %v", v, err)
		}
		if v, err := reports.RememberStale(ctx, "stale", time.Hour, time.Hour, one); v != 1 || err != nil {
			t.Errorf("RememberStale = %d, %v", v, err)
		}
		if l, err := reports.Lock(ctx, "k", time.Hour); l == nil || err != nil {
			t.Errorf("Lock = %v, %v", l, err)
		}
		if l, err := reports.LockWait(ctx, "k", time.Hour, time.Millisecond); l != nil || err != nil {
			t.Errorf("LockWait = %v, %v, want it held", l, err)
		}
		if err := reports.Hit(ctx, "login", "", limit); err != nil {
			t.Errorf("Hit = %v", err)
		}
		throttled := reports.Throttle[core.NoInput]("login", nil, limit)
		next := func(context.Context) error { return nil }
		if err := throttled(ctx, core.NoInput{}, next); !errors.As(err, new(cache.TooManyAttempts)) {
			t.Errorf("Throttle = %v, want the count of Hit", err)
		}

		for _, key := range []string{"k", "stale"} {
			if _, ok, err := cache.Get[int](ctx, key); ok || err != nil {
				t.Errorf("Get(%s) on the default store = %v, %v", key, ok, err)
			}
		}
		if l, err := cache.Lock(ctx, "k", time.Hour); l == nil || err != nil {
			t.Errorf("Lock on the default store = %v, %v", l, err)
		}
		if err := cache.Hit(ctx, "login", "", limit); err != nil {
			t.Errorf("Hit on the default store = %v", err)
		}
		if err := errors.Join(reports.Clear(ctx, "login", ""), reports.Forget(ctx, "k")); err != nil {
			t.Error(err)
		}
		if _, ok, _ := reports.Get[int](ctx, "k"); ok {
			t.Error("Forget kept the value")
		}
		if err := reports.Hit(ctx, "login", "", limit); err != nil {
			t.Errorf("Hit after Clear = %v", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func TestUseNames(t *testing.T) {
	if err := run(t, nil, nil, func(ctx context.Context) {
		if _, _, err := cache.Use("reports").Get[int](ctx, "k"); !errors.Is(err, cache.ErrUnknownStore) || !strings.Contains(err.Error(), "reports") {
			t.Errorf("Get on an unknown store = %v, want ErrUnknownStore", err)
		}
		if l, err := cache.Use("reports").Lock(ctx, "k", time.Hour); l != nil || !errors.Is(err, cache.ErrUnknownStore) {
			t.Errorf("Lock on an unknown store = %v, %v", l, err)
		}
		_ = cache.Put(ctx, "k", 1, time.Hour)
		if v, _, err := cache.Use(cache.Memory).Get[int](ctx, "k"); v != 1 || err != nil {
			t.Errorf("Use(memory) = %d, %v, want the default store", v, err)
		}
		if _, ok, err := cache.Use(cache.Discard).Get[int](ctx, "k"); ok || err != nil {
			t.Errorf("Use(discard) = %v, %v", ok, err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	// A memory store next to a shared one.
	if err := run(t, nil, func(c *cache.Config) { c.Driver, c.Store = "mine", cache.NewMemory(nil) }, func(ctx context.Context) {
		_ = cache.Put(ctx, "k", 1, time.Hour)
		if _, ok, err := cache.Use(cache.Memory).Get[int](ctx, "k"); ok || err != nil {
			t.Errorf("Use(memory) = %v, %v, want a store of its own", ok, err)
		}
		if _, ok, err := cache.Use("mine").Get[int](ctx, "k"); !ok || err != nil {
			t.Errorf("Use(mine) = %v, %v, want the default store", ok, err)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPrefixesKeepStoresApart(t *testing.T) {
	server := cache.NewMemory(nil)
	driver := cache.Driver{Name: "mine", Open: func(string) (cache.Store, error) { return server, nil }}
	env := map[string]string{
		"CACHE_DRIVER": "mine", "CACHE_URL": "mine://x", "CACHE_PREFIX": "blog:",
		"CACHE_STORES": "reports,same", "CACHE_REPORTS_DRIVER": "mine", "CACHE_REPORTS_URL": "mine://x", "CACHE_REPORTS_PREFIX": "reports:",
		"CACHE_SAME_DRIVER": "mine", "CACHE_SAME_URL": "mine://x",
	}
	if err := run(t, env, func(c *cache.Config) { c.Drivers = []cache.Driver{driver} }, func(ctx context.Context) {
		if err := errors.Join(cache.Put(ctx, "k", 1, time.Hour), cache.Use("reports").Put(ctx, "k", 2, time.Hour)); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]int{"": 1, "same": 1, "reports": 2} {
			if v, _, err := cache.Use(name).Get[int](ctx, "k"); v != want || err != nil {
				t.Errorf("Use(%q) = %d, %v, want %d", name, v, err, want)
			}
		}
		if _, ok, _ := server.Get(ctx, "reports:value:k"); !ok {
			t.Error("the prefix of the store is not in its keys")
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStoresEnvironment(t *testing.T) {
	const url = "mine://ada:s3cret@x"
	drivers := func(c *cache.Config) {
		c.Drivers = []cache.Driver{
			{Name: "mine", Open: func(string) (cache.Store, error) { return cache.NewMemory(nil), nil }},
			{Name: "optional", Open: func(string) (cache.Store, error) { return cache.NewMemory(nil), nil }, Validate: func(url string) error {
				if url != "" {
					return errors.New("it must be empty")
				}
				return nil
			}},
		}
	}
	for name, tc := range map[string]struct {
		env  map[string]string
		want string // of the error, "" for none
	}{
		"driver of the store's name": {map[string]string{"CACHE_STORES": "memory, mine", "CACHE_MINE_URL": url}, ""},
		"url of the store":           {map[string]string{"CACHE_URL": url, "CACHE_STORES": "mine"}, "CACHE_MINE_DRIVER is mine but CACHE_MINE_URL is not set"},
		"driver without a url":       {map[string]string{"CACHE_STORES": "reports", "CACHE_REPORTS_DRIVER": "optional"}, ""},
		"url the driver refuses":     {map[string]string{"CACHE_STORES": "reports", "CACHE_REPORTS_DRIVER": "optional", "CACHE_REPORTS_URL": url}, "CACHE_REPORTS_URL: it must be empty"},
		"unknown driver":             {map[string]string{"CACHE_STORES": "reports"}, `CACHE_REPORTS_DRIVER is "reports": use one of memory, discard, failover, mine, optional`},
		"max entries":                {map[string]string{"CACHE_STORES": "reports", "CACHE_REPORTS_DRIVER": "memory", "CACHE_REPORTS_MAX_ENTRIES": "-1"}, "CACHE_REPORTS_MAX_ENTRIES is -1"},
		"invalid name":               {map[string]string{"CACHE_STORES": "Reports"}, `store name "Reports"`},
		"reserved driver":            {map[string]string{"CACHE_STORES": "driver"}, "reserved"},
		"reserved url":               {map[string]string{"CACHE_STORES": "url"}, "reserved"},
		"reserved prefix":            {map[string]string{"CACHE_STORES": "prefix"}, "reserved"},
		"reserved stores":            {map[string]string{"CACHE_STORES": "stores"}, "reserved"},
		"reserved failover":          {map[string]string{"CACHE_STORES": "failover"}, "reserved"},

		"failover over drivers":            {map[string]string{"CACHE_DRIVER": "failover", "CACHE_FAILOVER": "mine,memory", "CACHE_URL": url}, ""},
		"failover over stores":             {map[string]string{"CACHE_DRIVER": "failover", "CACHE_FAILOVER": "a,discard", "CACHE_STORES": "a", "CACHE_A_DRIVER": "memory"}, ""},
		"named failover":                   {map[string]string{"CACHE_DRIVER": "mine", "CACHE_URL": url, "CACHE_FAILOVER": "mine,memory", "CACHE_STORES": "safe", "CACHE_SAFE_DRIVER": "failover"}, ""},
		"unused failover":                  {map[string]string{"CACHE_FAILOVER": "redis,memory"}, ""},
		"failover without a list":          {map[string]string{"CACHE_DRIVER": "failover"}, "CACHE_FAILOVER is not set"},
		"failover over the unknown":        {map[string]string{"CACHE_DRIVER": "failover", "CACHE_FAILOVER": "redis,memory"}, `CACHE_FAILOVER lists "redis"`},
		"failover driver needs a url":      {map[string]string{"CACHE_DRIVER": "failover", "CACHE_FAILOVER": "mine,memory"}, "CACHE_FAILOVER lists mine but CACHE_URL is not set"},
		"failover over itself":             {map[string]string{"CACHE_DRIVER": "failover", "CACHE_FAILOVER": "memory,failover"}, "CACHE_FAILOVER is a loop"},
		"failover over a table":            {map[string]string{"CACHE_DRIVER": "failover", "CACHE_FAILOVER": "mine,optional", "CACHE_URL": url}, "CACHE_URL: it must be empty; add optional to CACHE_STORES to give it a CACHE_OPTIONAL_URL of its own"},
		"failover over a table of its own": {map[string]string{"CACHE_DRIVER": "failover", "CACHE_FAILOVER": "mine,optional", "CACHE_URL": url, "CACHE_STORES": "optional"}, ""},
		"prefix of a failover":             {map[string]string{"CACHE_FAILOVER": "memory", "CACHE_STORES": "safe", "CACHE_SAFE_DRIVER": "failover", "CACHE_SAFE_PREFIX": "safe:"}, "CACHE_SAFE_PREFIX has no effect with the driver failover"},
		"url of a failover":                {map[string]string{"CACHE_FAILOVER": "memory", "CACHE_STORES": "safe", "CACHE_SAFE_DRIVER": "failover", "CACHE_SAFE_URL": url}, "CACHE_SAFE_URL has no effect with the driver failover"},
		"max entries of a failover":        {map[string]string{"CACHE_FAILOVER": "memory", "CACHE_STORES": "safe", "CACHE_SAFE_DRIVER": "failover", "CACHE_SAFE_MAX_ENTRIES": "5"}, "CACHE_SAFE_MAX_ENTRIES has no effect with the driver failover"},
		"failover twice over a store":      {map[string]string{"CACHE_DRIVER": "failover", "CACHE_FAILOVER": "memory,discard,memory"}, "CACHE_FAILOVER lists memory twice"},
		"failover loop":                    {map[string]string{"CACHE_DRIVER": "failover", "CACHE_FAILOVER": "a,memory", "CACHE_STORES": "a", "CACHE_A_DRIVER": "failover"}, "CACHE_FAILOVER is a loop"},
	} {
		t.Run(name, func(t *testing.T) {
			err := run(t, tc.env, drivers, func(context.Context) {})
			if (err != nil) != (tc.want != "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("New = %v, want %q", err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), "s3cret") {
				t.Errorf("the error quotes the URL: %v", err)
			}
		})
	}
}

func TestStoresLifecycle(t *testing.T) {
	opened := map[string]*closer{}
	open := func(url string) (cache.Store, error) {
		if url == "bad" {
			return nil, errors.New("no such host")
		}
		opened[url] = &closer{Store: cache.NewMemory(nil)}
		return opened[url], nil
	}
	options := func(second string) origo.Options[core.App] {
		return origo.Options[core.App]{
			Env: origo.NewEnv(map[string]string{
				"CACHE_DRIVER": "failover", "CACHE_FAILOVER": "a,mine", "CACHE_URL": "default",
				"CACHE_STORES": "a,b", "CACHE_A_DRIVER": "mine", "CACHE_A_URL": "a", "CACHE_B_DRIVER": "mine", "CACHE_B_URL": second,
			}),
			Configure: func(cfg *origo.Config, _ *origo.Env) {
				origo.Section[cache.Config](cfg).Drivers = []cache.Driver{{Name: "mine", Open: open}}
			},
			Register: func(*core.App) {},
		}
	}
	app, err := origo.New(options("b"))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{"a", "b", "default"} {
		if opened[url] == nil || opened[url].closed != 1 {
			t.Errorf("store %s = %+v, want it opened and closed once", url, opened[url])
		}
	}
	clear(opened)
	if _, err := origo.New(options("bad")); err == nil || !strings.Contains(err.Error(), "CACHE_B_URL: no such host") {
		t.Errorf("New = %v, want the variable of the store", err)
	}
	if opened["a"] == nil || opened["a"].closed != 1 {
		t.Error("a failed start left a store open")
	}
}

func TestDescribeAndDeploy(t *testing.T) {
	builtin := func(command string, env map[string]string) string {
		t.Helper()
		o := origo.Options[core.App]{Env: origo.NewEnv(env), Register: func(*core.App) {}, Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[cache.Config](cfg).Drivers = []cache.Driver{{Name: "mine", Open: func(string) (cache.Store, error) { return cache.NewMemory(nil), nil }}}
		}}
		var out, errOut bytes.Buffer
		if _, code := origo.Builtin(o, []string{command}, &out, &errOut); code != 0 {
			t.Fatalf("%s = %d: %s", command, code, errOut.String())
		}
		return out.String()
	}
	env := map[string]string{
		"CACHE_DRIVER": "failover", "CACHE_FAILOVER": "mine,discard", "CACHE_URL": "mine://ada:s3cret@x",
		"CACHE_STORES": "reports,off", "CACHE_REPORTS_DRIVER": "memory", "CACHE_OFF_DRIVER": "discard",
	}
	if out := builtin("about", env); !strings.Contains(out, "failover(mine,discard); off: discard, reports: memory") || strings.Contains(out, "s3cret") {
		t.Errorf("about:\n%s", out)
	}
	if out := builtin("deploy:check", env); !strings.Contains(out, "CACHE_OFF_DRIVER is discard") || !strings.Contains(out, "CACHE_FAILOVER lists discard") || strings.Contains(out, "CACHE_DRIVER is") {
		t.Errorf("deploy:check:\n%s", out)
	}
	if out := builtin("deploy:check", map[string]string{"CACHE_DRIVER": "discard"}); !strings.Contains(out, "CACHE_DRIVER is discard") {
		t.Errorf("deploy:check:\n%s", out)
	}
	if out := builtin("deploy:check", map[string]string{"CACHE_DRIVER": "failover", "CACHE_FAILOVER": "memory,mine", "CACHE_URL": "mine://x"}); !strings.Contains(out, "CACHE_FAILOVER starts with memory") {
		t.Errorf("deploy:check:\n%s", out)
	}
}

// The setup of the documentation: a default store that fails over, and one for reports.
func reportsApp(vars map[string]string) origo.Options[core.App] {
	type total struct {
		Orders int `json:"orders"`
	}
	count := func(context.Context) (total, error) { return total{Orders: 3}, nil }
	return origo.Options[core.App]{
		Env:    origo.NewEnv(vars),
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			open := func(string) (cache.Store, error) { return nil, errors.New("no server in tests") }
			anyURL := func(string) error { return nil }
			origo.Section[cache.Config](cfg).Drivers = []cache.Driver{{Name: "redis", Open: open}, {Name: "database", Open: open, Validate: anyURL}}
		},
		Register: func(a *core.App) {
			a.HTTP("GET /stats").Command(func(ctx context.Context, _ core.NoInput) (total, core.NoErrors) {
				out, err := cache.Remember(ctx, "stats", time.Minute, count)
				return out, err
			})
			a.HTTP("PUT /reports").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				err := cache.Use("reports").Put(ctx, "2026-12", total{Orders: 3}, 24*time.Hour)
				return core.NoOutput{}, err
			})
		},
	}
}

func TestIsolate(t *testing.T) {
	logs(t)
	o, stores := cachetest.Isolate(reportsApp(map[string]string{
		"CACHE_DRIVER":         "failover",
		"CACHE_FAILOVER":       "redis,memory",
		"CACHE_URL":            "redis://cache:6379",
		"CACHE_STORES":         "reports",
		"CACHE_REPORTS_DRIVER": "database",
	}))
	clock := origotest.FreezeTime(time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC))
	c := origotest.New(t, o, origotest.WithClock(clock))
	stores.Fail("redis")
	c.HTTP("GET /stats").OK()
	c.HTTP("PUT /reports").OK()
	if r, m, d := stores.Len("redis"), stores.Len("memory"), stores.Len("reports"); r != 0 || m != 1 || d != 1 {
		t.Errorf("%d, %d and %d entries in redis, memory and reports, want 0, 1 and 1", r, m, d)
	}
	clock.Travel(time.Minute)
	if n := stores.Len("memory"); n != 0 {
		t.Errorf("%d entries after their ttl, want 0", n)
	}
	stores.Restore("redis")
	c.HTTP("GET /stats").OK()
	if n := stores.Len("redis"); n != 1 {
		t.Errorf("%d entries in the restored store, want 1", n)
	}
	stores.Fail("reports")
	if c.HTTP("PUT /reports").Err == nil {
		t.Error("a store that is down kept a value")
	}

	defer func() {
		if p, _ := recover().(string); !strings.Contains(p, "memory, redis, reports") {
			t.Errorf("Fail of an unknown store panicked with %q, want the names there are", p)
		}
	}()
	stores.Fail("rediss")
}

// The test of the documentation: the variables of the test decide which stores exist.
func TestIsolateReadsTheTestEnvironment(t *testing.T) {
	logs(t)
	options := reportsApp(nil)
	options.Env = nil // as in bootstrap: the process environment
	t.Setenv("CACHE_DRIVER", "failover")
	t.Setenv("CACHE_FAILOVER", "redis,memory")
	o, stores := cachetest.Isolate(options)
	c := origotest.New(t, o)
	stores.Fail("redis")
	c.HTTP("GET /stats").OK()
	if n := stores.Len("memory"); n != 1 {
		t.Errorf("%d entries in the fallback store, want 1", n)
	}
}

// The default store goes by the name of its driver.
func TestIsolateDefaultStore(t *testing.T) {
	o, stores := cachetest.Isolate(reportsApp(map[string]string{"CACHE_DRIVER": "redis", "CACHE_URL": "redis://cache:6379"}))
	c := origotest.New(t, o)
	c.HTTP("GET /stats").OK()
	if n := stores.Len("redis"); n != 1 {
		t.Errorf("%d entries, want 1", n)
	}
	stores.Fail("redis")
	if c.HTTP("GET /stats").Err == nil {
		t.Error("the command worked without its store")
	}
}

func TestFakeContract(t *testing.T) {
	o, _ := cachetest.Isolate(reportsApp(nil))
	var cmd *core.Command[core.NoInput, core.NoOutput]
	o.Register = func(a *core.App) {
		cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			cachetest.Run(t, func(t *testing.T) cache.Store {
				s, err := cache.StoreOf(ctx, "")
				if err != nil {
					t.Fatal(err)
				}
				return s
			})
			return core.NoOutput{}, nil
		})
	}
	if _, err := origo.New(o); err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
}

func TestIsolateLimits(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC))
	o, stores := cachetest.Isolate(origo.Options[core.App]{
		Config: origo.Config{Clock: clock.Now},
	})
	var cmd *core.Command[core.NoInput, core.NoOutput]
	o.Register = func(a *core.App) {
		cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			s, err := cache.StoreOf(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := s.(cache.StatusLimiter); !ok {
				t.Fatal("isolated store does not implement StatusLimiter")
			}
			limit := cache.Limit{Max: 1, Per: time.Minute}
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			if err := cache.Hit(canceled, "api", "ada", limit); !errors.Is(err, context.Canceled) {
				t.Errorf("Hit with canceled ctx = %v, want context.Canceled", err)
			}
			if n := stores.Len("memory"); n != 0 {
				t.Errorf("Len after canceled Hit = %d, want 0", n)
			}
			if err := cache.Hit(ctx, "api", "ada", limit); err != nil {
				t.Fatal(err)
			}
			if n := stores.Len("memory"); n != 1 {
				t.Errorf("Len after Hit = %d, want 1", n)
			}
			stores.Fail("memory")
			if err := cache.Hit(ctx, "api", "ada", limit); !errors.Is(err, cachetest.ErrDown) {
				t.Errorf("Hit while down = %v, want ErrDown", err)
			}
			stores.Restore("memory")
			clock.Travel(time.Minute)
			if n := stores.Len("memory"); n != 0 {
				t.Errorf("Len after expiry = %d, want 0", n)
			}
			return core.NoOutput{}, nil
		})
	}
	if _, err := origo.New(o); err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
}

package cachetest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cache"
)

// ErrDown is the error of every call on a store after Fake.Fail.
var ErrDown = errors.New("cachetest: the store is down")

// Fake is the stores of an app under test. Isolate returns one.
type Fake struct {
	mu     sync.Mutex
	stores map[string]*store
}

// Isolate replaces every store of the app with a memory store of its own, after its
// configuration runs, so a test needs no server and starts empty. A failover still
// tries its stores in order, when the test selects it as production does:
//
//	t.Setenv("CACHE_DRIVER", "failover")
//	t.Setenv("CACHE_FAILOVER", "redis,memory")
//	opts, stores := cachetest.Isolate(bootstrap.Options())
//	c := origotest.New(t, opts)
//	stores.Fail("redis")
//	c.HTTP("GET /stats").OK()
//
// The names are those of cache.Use: the stores of CACHE_STORES, those of
// CACHE_FAILOVER, and the driver of CACHE_DRIVER for the default store. They exist once
// the app does.
func Isolate[S any](o origo.Options[S]) (origo.Options[S], *Fake) {
	f := &Fake{stores: map[string]*store{}}
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		f.replace(origo.Section[cache.Config](cfg))
	}
	return o, f
}

// replace sets the Store of everything in c but the failovers.
func (f *Fake) replace(c *cache.Config) {
	failover := c.Store == nil && c.Driver == cache.Failover
	if !failover {
		c.Store = f.open(c.Driver, c.Now)
	}
	c.Stores = maps.Clone(c.Stores)
	if c.Stores == nil {
		c.Stores = map[string]cache.StoreConfig{}
	}
	for name, sc := range c.Stores {
		if sc.Store == nil && sc.Driver == cache.Failover {
			failover = true
			continue
		}
		sc.Store = f.open(name, c.Now)
		c.Stores[name] = sc
	}
	if !failover {
		return
	}
	for _, name := range c.Failover {
		// The app must still refuse a list that tries itself.
		if _, ok := c.Stores[name]; !ok && name != cache.Failover {
			c.Stores[name] = cache.StoreConfig{Store: f.open(name, c.Now)}
		}
	}
}

// open returns the store called name. Two apps made from the same options share it, as
// two instances of an app share a server.
func (f *Fake) open(name string, now func() time.Time) *store {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.stores[name]
	if s == nil {
		s = &store{memory: cache.NewMemoryStore(now).(cache.StatusLimiter), keys: map[string]bool{}}
		f.stores[name] = s
	}
	return s
}

// store returns the store called name, and panics when the app has none: a test that
// fails a store nobody uses would prove nothing.
func (f *Fake) store(name string) *store {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.stores[name]
	if s == nil {
		panic(fmt.Sprintf("cachetest: the app has no store %q, only: %s; CACHE_DRIVER, CACHE_FAILOVER and CACHE_STORES of the test decide which it has", name, strings.Join(slices.Sorted(maps.Keys(f.stores)), ", ")))
	}
	return s
}

// Fail makes every call on the store called name return ErrDown, until Restore. It keeps
// its values. Like Restore and Len, it panics if the app has no such store.
func (f *Fake) Fail(name string) { f.store(name).setDown(true) }

// Restore ends Fail. A failover goes back to the store once its 10 seconds of rest have
// passed on the app's clock, which a test moves with origotest.WithClock.
func (f *Fake) Restore(name string) { f.store(name).setDown(false) }

// Len returns how many entries the store called name holds: values, counters, limits and
// locks that have not expired. It works while the store is down too.
func (f *Fake) Len(name string) int {
	s := f.store(name)
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for key := range s.keys {
		if _, ok, _ := s.memory.Get(s.last, key); ok {
			n++
		}
	}
	return n
}

// store is a memory store that can be down.
type store struct {
	memory cache.StatusLimiter

	mu   sync.Mutex
	down bool
	keys map[string]bool // every key written
	last context.Context // of a call that wrote, for its app's clock
}

func (s *store) setDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
}

func (s *store) err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return ErrDown
	}
	return nil
}

// write is err for a call that may create key.
func (s *store) write(ctx context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return ErrDown
	}
	s.keys[key], s.last = true, context.WithoutCancel(ctx)
	return nil
}

func (s *store) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := s.err(); err != nil {
		return nil, false, err
	}
	return s.memory.Get(ctx, key)
}

func (s *store) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if err := s.write(ctx, key); err != nil {
		return err
	}
	return s.memory.Put(ctx, key, value, ttl)
}

func (s *store) CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	if err := s.write(ctx, key); err != nil {
		return false, err
	}
	return s.memory.CompareAndSwap(ctx, key, old, value, ttl)
}

func (s *store) Increment(ctx context.Context, key string, by int64, ttl time.Duration) (int64, error) {
	if err := s.write(ctx, key); err != nil {
		return 0, err
	}
	return s.memory.Increment(ctx, key, by, ttl)
}

func (s *store) Forget(ctx context.Context, key string) error {
	if err := s.err(); err != nil {
		return err
	}
	return s.memory.Forget(ctx, key)
}

func (s *store) ForgetIf(ctx context.Context, key string, value []byte) (bool, error) {
	if err := s.err(); err != nil {
		return false, err
	}
	return s.memory.ForgetIf(ctx, key, value)
}

var _ cache.StatusLimiter = (*store)(nil)

func (s *store) Take(ctx context.Context, key string, limits []cache.Limit) (time.Duration, error) {
	if err := s.write(ctx, key); err != nil {
		return 0, err
	}
	return s.memory.Take(ctx, key, limits)
}

func (s *store) TakeStatus(ctx context.Context, key string, limits []cache.Limit) (cache.LimitStatus, error) {
	if err := s.write(ctx, key); err != nil {
		return cache.LimitStatus{}, err
	}
	return s.memory.TakeStatus(ctx, key, limits)
}

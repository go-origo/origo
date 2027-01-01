// Package cache stores short-lived values, takes locks and limits call rates for
// origo apps.
//
// Importing the package registers it as an origo module: New and Run configure
// it from the CACHE_* environment variables and fail at startup on a bad value.
// Commands then call the package functions with their ctx:
//
//	stats, err := cache.Remember(ctx, "stats", time.Minute, loadStats)
//
// Values are stored as JSON, so a value read back is always a copy. A limit on a
// command is middleware, the same on every channel:
//
//	a.With(cache.Throttle("search", byUser, cache.Limit{Max: 60, Per: time.Minute}))
//
// The memory driver keeps everything in the process, up to Config.MaxEntries
// entries: each app, and so each test, starts empty, and several instances of an app do not share values, locks
// or limits. origo/cache/redis and origo/cache/database (PostgreSQL or SQLite) are
// drivers that share them and keep them over a restart. The discard driver keeps
// nothing, which turns caching off.
//
// cron.OnOneRunner and cron.WithoutOverlapping keep their locks here too.
//
// # Several stores
//
// CACHE_STORES names more stores, which Use selects. A store has the driver of its own
// name unless CACHE_<NAME>_DRIVER says otherwise:
//
//	CACHE_DRIVER=redis
//	CACHE_URL=redis://cache:6379
//	CACHE_STORES=reports
//	CACHE_REPORTS_DRIVER=database
//
//	err := cache.Use("reports").Put(ctx, "2026-12", report, 24*time.Hour)
//
// CACHE_<NAME>_URL and CACHE_<NAME>_PREFIX are the other settings. Two stores on one
// server share their keys unless one has a prefix of its own.
//
// # Failover
//
// The failover driver keeps the app running while a store is down. It tries the stores
// of CACHE_FAILOVER in order, each a name of CACHE_STORES or a driver, which uses
// CACHE_URL:
//
//	CACHE_DRIVER=failover
//	CACHE_FAILOVER=redis,memory
//	CACHE_URL=redis://cache:6379?dial_timeout=1s&dialer_retries=1&read_timeout=1s
//
// Memory is not shared between the instances of an app; the database is. It needs
// settings of its own, since CACHE_URL is the address of Redis:
//
//	CACHE_FAILOVER=redis,database
//	CACHE_STORES=database
//
// A store that fails is skipped for 10 seconds, except the last one. A missing key is no
// failure, nor is a call whose own deadline passed, so keep the timeouts of the driver
// shorter than those of your commands. Above, dial_timeout is for a server that can't
// be reached, and read_timeout for one that stopped answering. What to know:
//
//   - Stores do not copy values to each other. A value replaced or forgotten during the
//     outage comes back when the first store does: a short ttl limits that.
//   - Limits fail over too, and count from zero in the next store: a looser limit is
//     better than an outage. That includes login limits.
//   - Locks do not, since two callers could hold the same one: they use the first store
//     only, and Lock returns its error while it is down. So do the locks of cron.
//
// Tests replace every store with cachetest.Isolate, and make one fail by name.
package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/commit"
	"github.com/go-origo/origo/internal/drivers"
)

// Names of the built-in drivers.
const (
	Memory   = "memory"   // values stay in the process
	Discard  = "discard"  // nothing is stored: every read misses and every lock is free
	Failover = "failover" // the first store of Config.Failover that works
)

// Driver opens the store of an app. Driver packages, such as origo/cache/redis,
// export one, which importing them adds to Config.Drivers.
type Driver struct {
	// Name is the CACHE_DRIVER value that selects the driver.
	Name string
	// Open returns the store at url, without connecting: inspection commands such
	// as route:list open it too. Its error must not quote url. A Store that is also
	// an io.Closer is closed with the app.
	Open func(url string) (Store, error)
	// Validate checks url, which may be empty, without side effects, for env:check. Its
	// error must not quote url. Nil only requires a url.
	Validate func(url string) error
}

// RegisterDriver adds d to the Config.Drivers of every app of the program, and returns d. A
// driver package calls it, so that importing the package is enough:
//
//	var Driver = cache.RegisterDriver(cache.Driver{...})
func RegisterDriver(d Driver) Driver {
	return drivers.Register(d, func(c *Config) *[]Driver { return &c.Drivers })
}

// Forever is the ttl of a value that does not expire.
const Forever time.Duration = math.MaxInt64

// Config is the cache module configuration. Override it in bootstrap with
// origo.Section[cache.Config](cfg).
type Config struct {
	// Driver is where values are stored (CACHE_DRIVER): Memory, the default, Discard,
	// Failover, or the name of one of Drivers.
	Driver string
	// Drivers are the drivers Driver may name besides the built-in ones.
	// Importing the package of one adds it. Append one of the app's own, which
	// replaces an imported one with its name.
	Drivers []Driver
	// URL is the address Drivers connect to (CACHE_URL), such as
	// redis://localhost:6379/1. Memory ignores it.
	URL string
	// Prefix starts every key (CACHE_PREFIX), to keep apps that share a store apart.
	Prefix string
	// Failover lists what the Failover driver tries, in order (CACHE_FAILOVER): names of
	// Stores, or drivers, which use URL and Prefix.
	Failover []string
	// Stores defines more stores, selected with Use(name). Environment variables:
	// CACHE_STORES=a,b with CACHE_<NAME>_DRIVER, CACHE_<NAME>_URL, CACHE_<NAME>_PREFIX
	// and CACHE_<NAME>_MAX_ENTRIES.
	Stores map[string]StoreConfig
	// MaxEntries bounds the memory driver (CACHE_MAX_ENTRIES): values, locks and
	// limit counts together. 0 selects DefaultMaxEntries. When it is full, a new
	// key drops the value stored by Put or Remember that expires first. Locks,
	// limits, counters and what Add stored are never dropped: once they fill the
	// store, a new key fails with ErrFull until one of them expires. So a client
	// that chooses the keys of a limit can make other new keys fail, but can never
	// reset a count. Other drivers ignore it.
	MaxEntries int
	// Store replaces Driver with a store of your own. Whoever sets it closes it.
	Store Store
	// Now is the clock of the memory driver and of the limits in any other store,
	// unless it is a Limiter, which counts on its own clock. Nil uses core.Now: the
	// app's clock (origo.Config.Clock, origotest.FreezeTime). It must be safe for
	// concurrent use.
	Now func() time.Time
}

var module = origo.Register(origo.Module[Config, *stores]{
	Name:    "cache",
	Default: Config{Driver: Memory},
	Env: func(c *Config, env *origo.Env) {
		c.Driver = env.String("DRIVER", c.Driver)
		c.URL = env.String("URL", c.URL)
		c.Prefix = env.String("PREFIX", c.Prefix)
		c.MaxEntries = env.Int("MAX_ENTRIES", c.MaxEntries)
		if f := env.List("FAILOVER"); f != nil {
			c.Failover = f
		}
		for _, name := range env.List("STORES") {
			if c.Stores == nil {
				c.Stores = map[string]StoreConfig{}
			}
			prefix := strings.ToUpper(name) + "_"
			c.Stores[name] = StoreConfig{
				Driver:     env.String(prefix+"DRIVER", ""),
				URL:        env.String(prefix+"URL", ""),
				Prefix:     env.String(prefix+"PREFIX", ""),
				MaxEntries: env.Int(prefix+"MAX_ENTRIES", 0),
			}
		}
	},
	Validate: validate,
	Start:    start,
	Stop:     stop,
	Deploy:   deploy,
	Describe: describe,
})

// state is one store of an app and the loads in progress for it.
type state struct {
	store  Store
	closer io.Closer // a store that a driver opened
	prefix string
	desc   string
	now    func(context.Context) time.Time
	locks  *state // whose store keeps the locks: this one, or the first of a failover

	mu           sync.Mutex
	flights      map[string]*flight
	staleFlights map[string]*flight
	refreshing   map[string]context.CancelFunc
	stopping     bool
	wg           sync.WaitGroup
}

// clockOf turns Config.Now into the clock of a call: nil is the app's, core.Now.
func clockOf(now func() time.Time) func(context.Context) time.Time {
	if now == nil {
		return core.Now
	}
	return func(context.Context) time.Time { return now() }
}

type staleEntry[T any] struct {
	Value      T     `json:"value"`
	FreshUntil int64 `json:"freshUntil"`
}

// RememberStale returns a cached value while refreshing it after fresh has
// elapsed. A stale value remains available for stale more time. Concurrent misses
// and background refreshes are coalesced per key in each app; a miss in a
// db.Transaction loads by itself, and a refresh runs outside it. The loader must
// honor cancellation so app shutdown can wait for background work to finish.
func RememberStale[T any](ctx context.Context, key string, fresh, stale time.Duration, load func(context.Context) (T, error)) (T, error) {
	return Cache{}.RememberStale(ctx, key, fresh, stale, load)
}

// RememberStale is the function RememberStale on the store of c.
func (c Cache) RememberStale[T any](ctx context.Context, key string, fresh, stale time.Duration, load func(context.Context) (T, error)) (T, error) {
	var zero T
	s, err := c.state(ctx)
	if err != nil {
		return zero, err
	}
	if err := checkTTL(fresh); err != nil {
		return zero, err
	}
	if err := checkTTL(stale); err != nil {
		return zero, err
	}
	ttl := Forever
	if fresh <= Forever-stale {
		ttl = fresh + stale
	}
	for {
		raw, ok, err := s.store.Get(ctx, s.valueKey(key))
		if err != nil {
			return zero, err
		}
		if ok {
			entry, err := decode[staleEntry[T]](key, raw)
			if err == nil && entry.FreshUntil != 0 {
				if s.now(ctx).UnixNano() >= entry.FreshUntil {
					refreshStale(ctx, s, key, raw, fresh, ttl, load)
				}
				return entry.Value, nil
			}
		}
		if commit.From(ctx) != nil {
			// As in Remember.
			if raw, err = storeStale(ctx, s, key, fresh, ttl, load); err != nil {
				return zero, err
			}
			entry, err := decode[staleEntry[T]](key, raw)
			return entry.Value, err
		}
		s.mu.Lock()
		f, exists := s.staleFlights[key]
		if !exists {
			f = &flight{done: make(chan struct{}), retry: true}
			s.staleFlights[key] = f
		}
		s.mu.Unlock()
		if !exists {
			staleLoad(ctx, s, f, key, fresh, ttl, load)
		} else {
			select {
			case <-ctx.Done():
				return zero, ctx.Err()
			case <-f.done:
			}
			if f.retry {
				continue
			}
		}
		if f.err != nil {
			return zero, f.err
		}
		entry, err := decode[staleEntry[T]](key, f.raw)
		return entry.Value, err
	}
}

func storeStale[T any](ctx context.Context, s *state, key string, fresh, ttl time.Duration, load func(context.Context) (T, error)) ([]byte, error) {
	v, err := load(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now(ctx).UnixNano()
	until := int64(Forever)
	if now <= int64(Forever)-int64(fresh) {
		until = now + int64(fresh)
	}
	raw, err := encode(key, staleEntry[T]{Value: v, FreshUntil: until})
	if err != nil {
		return nil, err
	}
	return raw, s.store.Put(ctx, s.valueKey(key), raw, ttl)
}

func staleLoad[T any](ctx context.Context, s *state, f *flight, key string, fresh, ttl time.Duration, load func(context.Context) (T, error)) {
	defer func() { s.mu.Lock(); delete(s.staleFlights, key); close(f.done); s.mu.Unlock() }()
	// Another flight can complete between the initial read and joining.
	raw, ok, err := s.store.Get(ctx, s.valueKey(key))
	if err == nil && ok {
		entry, decodeErr := decode[staleEntry[T]](key, raw)
		if decodeErr == nil && entry.FreshUntil != 0 {
			f.raw, f.retry = raw, false
			return
		}
	}
	if err == nil {
		raw, err = storeStale(ctx, s, key, fresh, ttl, load)
	}
	f.raw, f.err, f.retry = raw, err, err != nil && ctx.Err() != nil
}

func refreshStale[T any](ctx context.Context, s *state, key string, raw []byte, fresh, ttl time.Duration, load func(context.Context) (T, error)) {
	// Outside the caller's transaction, which it could disturb or outlive.
	bg, cancel := context.WithCancel(commit.With(context.WithoutCancel(ctx), nil))
	s.mu.Lock()
	if _, ok := s.refreshing[key]; ok || s.stopping {
		s.mu.Unlock()
		cancel()
		return
	}
	s.refreshing[key] = cancel
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		defer cancel()
		defer func() { _ = recover(); s.mu.Lock(); delete(s.refreshing, key); s.mu.Unlock() }()
		// Another refresh can complete between the caller's read and this one.
		if current, ok, err := s.store.Get(bg, s.valueKey(key)); err != nil || !ok || !bytes.Equal(current, raw) {
			return
		}
		_, _ = storeStale(bg, s, key, fresh, ttl, load)
	}()
}

// Values, locks and limits have key spaces of their own, so that no key of the
// app can reach a lock or a limit.
func (s *state) valueKey(key string) string { return s.prefix + "value:" + key }
func (s *state) lockKey(key string) string  { return s.locks.prefix + "lock:" + key }

func checkTTL(ttl time.Duration) error {
	if ttl <= 0 {
		return fmt.Errorf("cache: the ttl is %s: use a positive duration or cache.Forever", ttl)
	}
	return nil
}

// Get returns the value stored under key and whether there is one. It fails when
// the value does not decode into T.
func Get[T any](ctx context.Context, key string) (T, bool, error) {
	return Cache{}.Get[T](ctx, key)
}

// Get is the function Get on the store of c.
func (c Cache) Get[T any](ctx context.Context, key string) (T, bool, error) {
	var zero T
	s, err := c.state(ctx)
	if err != nil {
		return zero, false, err
	}
	raw, ok, err := s.store.Get(ctx, s.valueKey(key))
	if err != nil || !ok {
		return zero, false, err
	}
	v, err := decode[T](key, raw)
	return v, err == nil, err
}

// Put stores value under key for ttl, replacing what was there.
func Put[T any](ctx context.Context, key string, value T, ttl time.Duration) error {
	return Cache{}.Put(ctx, key, value, ttl)
}

// Put is the function Put on the store of c.
func (c Cache) Put[T any](ctx context.Context, key string, value T, ttl time.Duration) error {
	s, raw, err := c.prepare(ctx, key, value, ttl)
	if err != nil {
		return err
	}
	return s.store.Put(ctx, s.valueKey(key), raw, ttl)
}

// Add stores value under key for ttl only if key holds no value, and reports
// whether it did. Of several concurrent calls, one succeeds.
func Add[T any](ctx context.Context, key string, value T, ttl time.Duration) (bool, error) {
	return Cache{}.Add(ctx, key, value, ttl)
}

// Add is the function Add on the store of c.
func (c Cache) Add[T any](ctx context.Context, key string, value T, ttl time.Duration) (bool, error) {
	s, raw, err := c.prepare(ctx, key, value, ttl)
	if err != nil {
		return false, err
	}
	return s.store.CompareAndSwap(ctx, s.valueKey(key), nil, raw, ttl)
}

// Forget removes the value stored under key, if any.
func Forget(ctx context.Context, key string) error {
	return Cache{}.Forget(ctx, key)
}

// Forget is the function Forget on the store of c.
func (c Cache) Forget(ctx context.Context, key string) error {
	s, err := c.state(ctx)
	if err != nil {
		return err
	}
	return s.store.Forget(ctx, s.valueKey(key))
}

// Increment adds by, which may be negative, to the integer stored under key and
// returns the result. A missing key counts as 0 and gets ttl; an existing one
// keeps its expiry. Get[int64] reads the counter.
func Increment(ctx context.Context, key string, by int64, ttl time.Duration) (int64, error) {
	return Cache{}.Increment(ctx, key, by, ttl)
}

// Increment is the function Increment on the store of c.
func (c Cache) Increment(ctx context.Context, key string, by int64, ttl time.Duration) (int64, error) {
	s, err := c.state(ctx)
	if err != nil {
		return 0, err
	}
	if err := checkTTL(ttl); err != nil {
		return 0, err
	}
	return s.store.Increment(ctx, s.valueKey(key), by, ttl)
}

// Remember returns the value stored under key or, when there is none, calls load,
// stores its result for ttl and returns it. An error of load is returned and not
// stored. A stored value that does not decode into T counts as none, so a deploy
// that changes T loads again instead of failing until the ttl ends.
//
// Concurrent calls for the same key in one process share one load, which runs
// with the ctx of the first; if that ctx is canceled, a waiting call loads
// instead. A call in a db.Transaction loads by itself. load must not call Remember
// with the same key: it would wait for itself.
func Remember[T any](ctx context.Context, key string, ttl time.Duration, load func(context.Context) (T, error)) (T, error) {
	return Cache{}.Remember(ctx, key, ttl, load)
}

// Remember is the function Remember on the store of c.
func (c Cache) Remember[T any](ctx context.Context, key string, ttl time.Duration, load func(context.Context) (T, error)) (T, error) {
	var zero T
	s, err := c.state(ctx)
	if err != nil {
		return zero, err
	}
	if err := checkTTL(ttl); err != nil {
		return zero, err
	}
	for {
		raw, ok, err := s.store.Get(ctx, s.valueKey(key))
		if err != nil {
			return zero, err
		}
		if ok {
			if v, err := decode[T](key, raw); err == nil {
				return v, nil
			}
		}
		if commit.From(ctx) != nil {
			// The call that loads could be waiting for this transaction to end.
			if raw, err = loadOnce(ctx, s, key, ttl, load); err != nil {
				return zero, err
			}
			return decode[T](key, raw)
		}
		f, leader := s.join(key)
		if leader {
			lead(ctx, s, f, key, ttl, load)
		} else {
			select {
			case <-ctx.Done():
				return zero, ctx.Err()
			case <-f.done:
			}
			if f.retry {
				continue
			}
		}
		if f.err != nil {
			return zero, f.err
		}
		// Every caller decodes the stored bytes, the leader included: the result is
		// the same on a hit and on a miss, and no caller shares memory.
		return decode[T](key, f.raw)
	}
}

// flight is a load in progress. raw, err and retry are set before done closes.
type flight struct {
	done  chan struct{}
	raw   []byte
	err   error
	retry bool // the load did not finish for a reason of its own caller
}

// join returns the flight of key, and whether the caller started it and so must
// lead it. A store that keeps nothing has no load to share.
func (s *state) join(key string) (f *flight, leader bool) {
	if _, ok := s.store.(discard); ok {
		return &flight{done: make(chan struct{}), retry: true}, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.flights[key]; ok {
		return f, false
	}
	f = &flight{done: make(chan struct{}), retry: true}
	s.flights[key] = f
	return f, true
}

// lead runs the load the other callers of key wait for. A panic of load leaves
// f.retry set, so they do not wait forever or take it for a result.
func lead[T any](ctx context.Context, s *state, f *flight, key string, ttl time.Duration, load func(context.Context) (T, error)) {
	defer func() {
		s.mu.Lock()
		delete(s.flights, key)
		s.mu.Unlock()
		close(f.done)
	}()
	raw, err := loadOnce(ctx, s, key, ttl, load)
	f.raw, f.err, f.retry = raw, err, err != nil && ctx.Err() != nil
}

func loadOnce[T any](ctx context.Context, s *state, key string, ttl time.Duration, load func(context.Context) (T, error)) ([]byte, error) {
	// An earlier flight may have stored the value since the caller looked.
	raw, ok, err := s.store.Get(ctx, s.valueKey(key))
	if err != nil {
		return nil, err
	}
	if ok {
		if _, err := decode[T](key, raw); err == nil {
			return raw, nil
		}
	}
	v, err := load(ctx)
	if err != nil {
		return nil, err
	}
	if raw, err = encode(key, v); err != nil {
		return nil, err
	}
	return raw, s.store.Put(ctx, s.valueKey(key), raw, ttl)
}

func (c Cache) prepare[T any](ctx context.Context, key string, value T, ttl time.Duration) (*state, []byte, error) {
	s, err := c.state(ctx)
	if err != nil {
		return nil, nil, err
	}
	if err := checkTTL(ttl); err != nil {
		return nil, nil, err
	}
	raw, err := encode(key, value)
	return s, raw, err
}

func encode(key string, v any) ([]byte, error) {
	raw, err := channel.MarshalJSON(v)
	if err != nil {
		return nil, fmt.Errorf("cache: encode %q: %w", key, err)
	}
	return raw, nil
}

func decode[T any](key string, raw []byte) (T, error) {
	var v T
	if err := channel.UnmarshalJSON(raw, &v); err != nil {
		var zero T
		return zero, fmt.Errorf("cache: decode %q: %w", key, err)
	}
	return v, nil
}

// ErrNotInteger is returned by Increment for a key that holds something else
// than an integer, or whose result does not fit in an int64.
var ErrNotInteger = errors.New("cache: the value is not an integer that can be incremented")

func add(raw []byte, by int64) (int64, error) {
	n, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		return 0, ErrNotInteger
	}
	sum := n + by
	if (sum > n) != (by > 0) && by != 0 {
		return 0, ErrNotInteger
	}
	return sum, nil
}

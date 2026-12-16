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
//	a.With(cache.Throttle("search", cache.Limit{Max: 60, Per: time.Minute}, byUser))
//
// The memory driver keeps everything in the process: each app, and so each
// test, starts empty, and several instances of an app do not share values, locks
// or limits. Set Config.Store to share them.
package cache

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/internal/channel"
)

// Driver names where values are stored.
type Driver string

// Memory stores values in the process. It is the only driver so far.
const Memory Driver = "memory"

// Forever is the ttl of a value that does not expire.
const Forever time.Duration = math.MaxInt64

// Config is the cache module configuration. Override it in bootstrap with
// origo.Section[cache.Config](cfg).
type Config struct {
	// Driver is where values are stored (CACHE_DRIVER). Default Memory.
	Driver Driver
	// Prefix starts every key (CACHE_PREFIX), to keep apps that share a store apart.
	Prefix string
	// Store replaces Driver with a store of your own. Whoever sets it closes it.
	Store Store
	// Now is the clock the memory driver expires values with. Nil uses time.Now.
	// It must be safe for concurrent use.
	Now func() time.Time
}

var module = origo.Register(origo.Module[Config, *state]{
	Name:    "cache",
	Default: Config{Driver: Memory},
	Env: func(c *Config, env *origo.Env) {
		c.Driver = Driver(env.String("DRIVER", string(c.Driver)))
		c.Prefix = env.String("PREFIX", c.Prefix)
	},
	Start: start,
})

type state struct {
	store  Store
	prefix string

	mu      sync.Mutex
	flights map[string]*flight
}

func start(cfg Config) (*state, error) {
	s := &state{store: cfg.Store, prefix: cfg.Prefix, flights: map[string]*flight{}}
	if s.store != nil {
		return s, nil
	}
	if cfg.Driver != Memory {
		return nil, fmt.Errorf("CACHE_DRIVER is %q: use memory", cfg.Driver)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	s.store = newMemory(now)
	return s, nil
}

// Values, locks and limits have key spaces of their own, so that no key of the
// app can reach a lock or a limit.
func (s *state) valueKey(key string) string { return s.prefix + "value:" + key }
func (s *state) lockKey(key string) string  { return s.prefix + "lock:" + key }

func checkTTL(ttl time.Duration) error {
	if ttl <= 0 {
		return fmt.Errorf("cache: the ttl is %s: use a positive duration or cache.Forever", ttl)
	}
	return nil
}

// Get returns the value stored under key and whether there is one. It fails when
// the value does not decode into T.
func Get[T any](ctx context.Context, key string) (T, bool, error) {
	var zero T
	s, err := module.From(ctx)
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
	s, raw, err := prepare(ctx, key, value, ttl)
	if err != nil {
		return err
	}
	return s.store.Put(ctx, s.valueKey(key), raw, ttl)
}

// Add stores value under key for ttl only if key holds no value, and reports
// whether it did. Of several concurrent calls, one succeeds.
func Add[T any](ctx context.Context, key string, value T, ttl time.Duration) (bool, error) {
	s, raw, err := prepare(ctx, key, value, ttl)
	if err != nil {
		return false, err
	}
	return s.store.Add(ctx, s.valueKey(key), raw, ttl)
}

// Forget removes the value stored under key, if any.
func Forget(ctx context.Context, key string) error {
	s, err := module.From(ctx)
	if err != nil {
		return err
	}
	return s.store.Forget(ctx, s.valueKey(key))
}

// Increment adds by, which may be negative, to the integer stored under key and
// returns the result. A missing key counts as 0 and gets ttl; an existing one
// keeps its expiry. Get[int64] reads the counter.
func Increment(ctx context.Context, key string, by int64, ttl time.Duration) (int64, error) {
	s, err := module.From(ctx)
	if err != nil {
		return 0, err
	}
	if err := checkTTL(ttl); err != nil {
		return 0, err
	}
	n, _, err := s.store.Increment(ctx, s.valueKey(key), by, ttl)
	return n, err
}

// Remember returns the value stored under key or, when there is none, calls load,
// stores its result for ttl and returns it. An error of load is returned and not
// stored.
//
// Concurrent calls for the same key in one process share one load, which runs
// with the ctx of the first; if that ctx is canceled, a waiting call loads
// instead. load must not call Remember with the same key: it would wait for
// itself.
func Remember[T any](ctx context.Context, key string, ttl time.Duration, load func(context.Context) (T, error)) (T, error) {
	var zero T
	s, err := module.From(ctx)
	if err != nil {
		return zero, err
	}
	if err := checkTTL(ttl); err != nil {
		return zero, err
	}
	// Every caller decodes the stored bytes, the one that loaded included: the
	// result is the same on a hit and on a miss, and no caller shares memory.
	raw, err := s.remember(ctx, s.valueKey(key), ttl, func() ([]byte, error) {
		v, err := load(ctx)
		if err != nil {
			return nil, err
		}
		return encode(key, v)
	})
	if err != nil {
		return zero, err
	}
	return decode[T](key, raw)
}

// flight is a load in progress. raw, err and retry are set before done closes.
type flight struct {
	done  chan struct{}
	raw   []byte
	err   error
	retry bool // the load did not finish for a reason of its own caller
}

func (s *state) remember(ctx context.Context, key string, ttl time.Duration, load func() ([]byte, error)) ([]byte, error) {
	for {
		if raw, ok, err := s.store.Get(ctx, key); err != nil || ok {
			return raw, err
		}
		s.mu.Lock()
		f, waiting := s.flights[key]
		if !waiting {
			f = &flight{done: make(chan struct{}), retry: true}
			s.flights[key] = f
		}
		s.mu.Unlock()
		if !waiting {
			return s.lead(ctx, f, key, ttl, load)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-f.done:
		}
		if !f.retry {
			return f.raw, f.err
		}
	}
}

// lead runs the load the other callers of key wait for. A panic of load leaves
// f.retry set, so they do not wait forever or take it for a result.
func (s *state) lead(ctx context.Context, f *flight, key string, ttl time.Duration, load func() ([]byte, error)) ([]byte, error) {
	defer func() {
		s.mu.Lock()
		delete(s.flights, key)
		s.mu.Unlock()
		close(f.done)
	}()
	// An earlier flight may have stored the value since the caller looked.
	raw, ok, err := s.store.Get(ctx, key)
	if err == nil && !ok {
		if raw, err = load(); err == nil {
			err = s.store.Put(ctx, key, raw, ttl)
		}
	}
	if err != nil {
		raw = nil
	}
	f.raw, f.err, f.retry = raw, err, err != nil && ctx.Err() != nil
	return raw, err
}

func prepare[T any](ctx context.Context, key string, value T, ttl time.Duration) (*state, []byte, error) {
	s, err := module.From(ctx)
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

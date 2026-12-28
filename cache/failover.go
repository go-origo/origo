package cache

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"
)

// failoverRest is how long the failover driver skips a store that failed.
const failoverRest = 10 * time.Second

// failover is the store of the Failover driver: the first of its members that works.
// Locks do not come here: Lock uses the first member itself, since a lock that moves to
// another store is no lock.
type failover struct{ members []*member }

// member is a store of a failover and how it is doing.
type member struct {
	name  string
	state *state

	mu sync.Mutex
	// retry is when a call may try a store that failed again, zero while it works.
	retry time.Time
}

// attempt runs op on each member in turn until one answers. The last one is always
// tried.
func (f *failover) attempt[T any](ctx context.Context, op func(*state) (T, error)) (T, error) {
	var errs []error
	for i, m := range f.members {
		if i < len(f.members)-1 && m.resting(ctx) {
			continue
		}
		v, err := op(m.state)
		switch {
		case err == nil || answered(err):
			m.recovered(ctx)
			return v, err
		case ctx.Err() != nil:
			if timedOut(ctx, err) {
				m.failed(ctx, err)
			}
			return v, err
		}
		m.failed(ctx, err)
		errs = append(errs, fmt.Errorf("cache: store %s: %w", m.name, err))
	}
	var zero T
	return zero, errors.Join(errs...)
}

// timedOut reports whether err is the store's own timeout although ctx has ended. Any other
// error of a call that nobody waits for says nothing about the store.
func timedOut(ctx context.Context, err error) bool {
	if !errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	t, ok := errors.AsType[net.Error](err)
	return ok && t.Timeout()
}

// answered reports whether err comes from a store that works. A full memory store and a
// contended limit are among them: moving on would start the counts again for whoever
// causes them.
func answered(err error) bool {
	return errors.Is(err, ErrNotInteger) || errors.Is(err, ErrFull) || errors.Is(err, errBusy)
}

// resting reports whether the store failed less than failoverRest ago. After that the
// first call to ask tries it, and the others skip it for as long again.
func (m *member) resting(ctx context.Context) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.retry.IsZero() {
		return false
	}
	now := m.state.now(ctx)
	if now.Before(m.retry) {
		return true
	}
	m.retry = now.Add(failoverRest)
	return false
}

func (m *member) failed(ctx context.Context, err error) {
	m.mu.Lock()
	first := m.retry.IsZero()
	m.retry = m.state.now(ctx).Add(failoverRest)
	m.mu.Unlock()
	if first {
		slog.WarnContext(ctx, "cache: a store of CACHE_FAILOVER failed: the next one takes over", "store", m.name, "retry", failoverRest, "error", err)
	}
}

func (m *member) recovered(ctx context.Context) {
	m.mu.Lock()
	back := !m.retry.IsZero()
	m.retry = time.Time{}
	m.mu.Unlock()
	if back {
		slog.InfoContext(ctx, "cache: a store of CACHE_FAILOVER works again", "store", m.name)
	}
}

func (f *failover) Get(ctx context.Context, key string) ([]byte, bool, error) {
	var found bool
	value, err := f.attempt(ctx, func(s *state) (value []byte, err error) {
		value, found, err = s.store.Get(ctx, s.prefix+key)
		return value, err
	})
	return value, found && err == nil, err
}

func (f *failover) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	_, err := f.attempt(ctx, func(s *state) (struct{}, error) {
		return struct{}{}, s.store.Put(ctx, s.prefix+key, value, ttl)
	})
	return err
}

func (f *failover) CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	return f.attempt(ctx, func(s *state) (bool, error) {
		return s.store.CompareAndSwap(ctx, s.prefix+key, old, value, ttl)
	})
}

func (f *failover) Increment(ctx context.Context, key string, by int64, ttl time.Duration) (int64, error) {
	return f.attempt(ctx, func(s *state) (int64, error) {
		return s.store.Increment(ctx, s.prefix+key, by, ttl)
	})
}

func (f *failover) Forget(ctx context.Context, key string) error {
	_, err := f.attempt(ctx, func(s *state) (struct{}, error) {
		return struct{}{}, s.store.Forget(ctx, s.prefix+key)
	})
	return err
}

func (f *failover) ForgetIf(ctx context.Context, key string, value []byte) (bool, error) {
	return f.attempt(ctx, func(s *state) (bool, error) {
		return s.store.ForgetIf(ctx, s.prefix+key, value)
	})
}

// discard is the store of the Discard driver.
type discard struct{}

func (discard) Get(context.Context, string) ([]byte, bool, error)        { return nil, false, nil }
func (discard) Put(context.Context, string, []byte, time.Duration) error { return nil }
func (discard) Forget(context.Context, string) error                     { return nil }
func (discard) ForgetIf(context.Context, string, []byte) (bool, error)   { return true, nil }

func (discard) CompareAndSwap(context.Context, string, []byte, []byte, time.Duration) (bool, error) {
	return true, nil
}

func (discard) Increment(_ context.Context, _ string, by int64, _ time.Duration) (int64, error) {
	return by, nil
}

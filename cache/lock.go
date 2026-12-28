package cache

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"time"

	"github.com/go-origo/origo/internal/runlock"
)

// ErrLockLost is returned when a lock has expired or changed owners.
var ErrLockLost = errors.New("cache: the lock expired before its release")

// Held is a lock taken by Lock.
type Held struct {
	store Store
	key   string
	owner []byte
}

// Refresh extends a lock held by this owner. An expired or replaced lock returns ErrLockLost.
func (h *Held) Refresh(ctx context.Context, ttl time.Duration) error {
	if err := checkTTL(ttl); err != nil {
		return err
	}
	ok, err := h.store.CompareAndSwap(ctx, h.key, h.owner, h.owner, ttl)
	if err != nil {
		return err
	}
	if !ok {
		return ErrLockLost
	}
	return nil
}

// LockWait waits up to wait for a lock, returning nil if the time expires.
func LockWait(ctx context.Context, key string, ttl, wait time.Duration) (*Held, error) {
	return Cache{}.LockWait(ctx, key, ttl, wait)
}

// LockWait is the function LockWait on the store of c.
func (c Cache) LockWait(ctx context.Context, key string, ttl, wait time.Duration) (*Held, error) {
	if err := checkTTL(ttl); err != nil {
		return nil, err
	}
	if wait < 0 {
		return nil, fmt.Errorf("cache: lock wait must not be negative")
	}
	deadline := time.Now().Add(wait)
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, err := c.Lock(ctx, key, ttl)
		if h != nil || err != nil {
			return h, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, nil
		}
		delay := time.Millisecond << min(attempt, 6)
		delay = min(remaining, delay/2+mathrand.N(delay/2)) //nolint:gosec // jitter
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// Lock takes the lock named key, or returns nil when another caller holds it. It
// does not wait. The lock ends at Release or after ttl, whichever comes first, so
// ttl must outlast the work it protects:
//
//	lock, err := cache.Lock(ctx, "import", 10*time.Minute)
//	if err != nil {
//		return err
//	}
//	if lock == nil {
//		return ImportRunning{}
//	}
//	defer lock.Release(ctx)
//
// Locks and values have separate keys: Forget never drops a lock.
func Lock(ctx context.Context, key string, ttl time.Duration) (*Held, error) {
	return Cache{}.Lock(ctx, key, ttl)
}

// Lock is the function Lock on the store of c.
func (c Cache) Lock(ctx context.Context, key string, ttl time.Duration) (*Held, error) {
	s, err := c.state(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkTTL(ttl); err != nil {
		return nil, err
	}
	h := &Held{store: s.locks.store, key: s.lockKey(key), owner: []byte(rand.Text())}
	ok, err := h.store.CompareAndSwap(ctx, h.key, nil, h.owner, ttl)
	if err != nil || !ok {
		return nil, err
	}
	return h, nil
}

// Release gives the lock back, also when ctx is already canceled. It never
// releases a lock that someone else took after this one expired: it returns
// ErrLockLost, as it does when called twice.
func (h *Held) Release(ctx context.Context) error {
	return h.release(context.WithoutCancel(ctx))
}

func (h *Held) release(ctx context.Context) error {
	ok, err := h.store.ForgetIf(ctx, h.key, h.owner)
	if err != nil {
		return err
	}
	if !ok {
		return ErrLockLost
	}
	return nil
}

// cron takes, shows and clears the locks of OnOneRunner and WithoutOverlapping here,
// without importing this package.
func init() {
	runlock.Lock = func(ctx context.Context, key string, ttl time.Duration) (*runlock.Held, error) {
		// A store that hung can still take the lock after ctx ended, for nobody. So
		// the lock ends with ctx until the store confirmed it.
		first := ttl
		if deadline, ok := ctx.Deadline(); ok {
			first = min(ttl, max(time.Until(deadline), time.Millisecond))
		}
		h, err := Lock(ctx, key, first)
		if h == nil || err != nil {
			return nil, err
		}
		if first < ttl {
			if err := h.Refresh(ctx, ttl); err != nil {
				return nil, err
			}
		}
		lost := func(err error) error {
			if errors.Is(err, ErrLockLost) {
				return runlock.ErrLost
			}
			return err
		}
		return &runlock.Held{
			Refresh: func(ctx context.Context, ttl time.Duration) error { return lost(h.Refresh(ctx, ttl)) },
			Release: func(ctx context.Context) error { return lost(h.release(ctx)) }, // within the deadline of cron
		}, nil
	}
	runlock.IsHeld = func(ctx context.Context, key string) (bool, error) {
		s, err := module.From(ctx)
		if err != nil {
			return false, err
		}
		_, held, err := s.locks.store.Get(ctx, s.lockKey(key))
		return held, err
	}
	runlock.Clear = func(ctx context.Context, key string) (bool, error) {
		s, err := module.From(ctx)
		if err != nil {
			return false, err
		}
		owner, held, err := s.locks.store.Get(ctx, s.lockKey(key))
		if !held || err != nil {
			return false, err
		}
		// Not Forget: a run may have ended and another begun since Get.
		return s.locks.store.ForgetIf(ctx, s.lockKey(key), owner)
	}
	runlock.Shared = func(ctx context.Context) bool {
		s, err := module.From(ctx)
		if err != nil {
			return false
		}
		switch s.locks.store.(type) {
		case *memory, discard:
			return false
		}
		return true
	}
}

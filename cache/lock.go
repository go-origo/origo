package cache

import (
	"context"
	"crypto/rand"
	"errors"
	"time"
)

// ErrLockLost is returned by Release when the lock had already expired, so
// another caller may have held it in the meantime.
var ErrLockLost = errors.New("cache: the lock expired before its release")

// Held is a lock taken by Lock.
type Held struct {
	store Store
	key   string
	owner []byte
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
	s, err := module.From(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkTTL(ttl); err != nil {
		return nil, err
	}
	h := &Held{store: s.store, key: s.lockKey(key), owner: []byte(rand.Text())}
	ok, err := s.store.CompareAndSwap(ctx, h.key, nil, h.owner, ttl)
	if err != nil || !ok {
		return nil, err
	}
	return h, nil
}

// Release gives the lock back, also when ctx is already canceled. It never
// releases a lock that someone else took after this one expired: it returns
// ErrLockLost, as it does when called twice.
func (h *Held) Release(ctx context.Context) error {
	ok, err := h.store.ForgetIf(context.WithoutCancel(ctx), h.key, h.owner)
	if err != nil {
		return err
	}
	if !ok {
		return ErrLockLost
	}
	return nil
}

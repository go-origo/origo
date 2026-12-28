// Package runlock lets cron take locks that every copy of the app sees, without cron
// importing the cache module, which sets the functions.
package runlock

import (
	"context"
	"errors"
	"time"
)

// ErrLost is returned for a lock that had already expired.
var ErrLost = errors.New("runlock: the lock expired")

// Held is a lock that its caller holds. Refresh makes it end after ttl from now, and
// Release gives it back. Both only touch the caller's own lock.
type Held struct {
	Refresh func(ctx context.Context, ttl time.Duration) error
	Release func(ctx context.Context) error
}

// Lock takes the lock named key for at most ttl, without waiting. It returns nil when
// another caller holds it. The calls stop when their ctx ends, and that of Lock must
// carry the app. A Lock that failed leaves nothing in the store past the deadline of
// its ctx. It is nil in a program without origo/cache.
var Lock func(ctx context.Context, key string, ttl time.Duration) (*Held, error)

// Shared reports whether other processes see the locks of the app ctx carries:
// false for a store in the process's memory. Package cache sets it with Lock.
var Shared func(ctx context.Context) bool

// IsHeld reports whether some caller holds the lock named key, and Clear releases it
// whoever holds it, reporting whether it did. Package cache sets them with Lock.
var IsHeld, Clear func(ctx context.Context, key string) (bool, error)

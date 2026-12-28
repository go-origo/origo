// Package runlock lets cron take locks that every copy of the app sees, without cron
// importing the cache module, which sets the functions.
package runlock

import (
	"context"
	"errors"
	"time"
)

// ErrLost is returned by a release whose lock had already expired.
var ErrLost = errors.New("runlock: the lock expired before its release")

// Lock takes the lock named key for at most ttl, without waiting. It returns a nil
// release when another caller holds it. release gives back only the caller's own
// lock. Both stop when their ctx ends, and that of Lock must carry the app. A Lock
// that failed leaves nothing in the store past the deadline of its ctx. It is nil in
// a program without origo/cache.
var Lock func(ctx context.Context, key string, ttl time.Duration) (release func(context.Context) error, err error)

// Shared reports whether other processes see the locks of the app ctx carries:
// false for a store in the process's memory. Package cache sets it with Lock.
var Shared func(ctx context.Context) bool

// Held reports whether some caller holds the lock named key, and Clear releases it
// whoever holds it, reporting whether it did. Package cache sets them with Lock.
var Held, Clear func(ctx context.Context, key string) (bool, error)

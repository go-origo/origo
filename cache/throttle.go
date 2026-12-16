package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"time"

	"github.com/go-origo/origo/core"
)

// Limit allows Max calls in each window of length Per. The window starts at the
// first call and does not slide: up to twice Max calls can land around its end.
type Limit struct {
	Max int
	Per time.Duration
}

func (l Limit) check(name string) error {
	if l.Max < 1 || l.Per <= 0 {
		return fmt.Errorf("cache: the limit %q allows %d calls per %s: use at least 1 call and a positive duration", name, l.Max, l.Per)
	}
	return nil
}

// TooManyAttempts is returned when a limit is used up. HTTP answers 429 with a
// Retry-After header; on every channel the message says how long to wait.
type TooManyAttempts struct {
	core.Limited[TooManyAttempts]
	// RetryAfter is the seconds until the window ends, rounded up.
	RetryAfter int `http:"header=Retry-After"`
}

// Error is the message clients see, such as "too many attempts: retry in 30s".
func (e TooManyAttempts) Error() string {
	return fmt.Sprintf("too many attempts: retry in %s", time.Duration(e.RetryAfter)*time.Second)
}

// Throttle returns middleware that lets limit.Max calls through in each
// limit.Per for every key, and answers the others with TooManyAttempts.
//
// key picks what is counted from the input of the middleware, which like any
// middleware input binds headers, body fields or resolvers:
//
//	type caller struct {
//		User auth.User `ext:"auth"`
//	}
//
//	a.With(cache.Throttle("search", cache.Limit{Max: 60, Per: time.Minute},
//		func(_ context.Context, in caller) string { return in.User.Name }))
//
// Calls with the same key share a count, including those for which key returns
// "". A nil key counts all calls together. Throttles with the same name share
// their counts, so one limit can cover several commands.
//
// It panics if limit is not positive, which fails the app at startup. When the
// store fails, so does the call.
func Throttle[In any](name string, limit Limit, key func(context.Context, In) string) func(context.Context, In, core.Next) core.Err[TooManyAttempts] {
	if err := limit.check(name); err != nil {
		panic(err.Error())
	}
	return func(ctx context.Context, in In, next core.Next) core.Err[TooManyAttempts] {
		var k string
		if key != nil {
			k = key(ctx, in)
		}
		if err := Hit(ctx, name, limit, k); err != nil {
			return err
		}
		err := next(ctx)
		return err
	}
}

// Hit counts one attempt for key and returns TooManyAttempts when limit is used
// up. Use it where the middleware does not fit, such as a login that must count
// only failures: Hit before checking the password, then Clear once it is right.
// Counting first is what stops a burst of parallel guesses.
func Hit(ctx context.Context, name string, limit Limit, key string) error {
	s, err := module.From(ctx)
	if err != nil {
		return err
	}
	if err := limit.check(name); err != nil {
		return err
	}
	n, left, err := s.store.Increment(ctx, s.limitKey(name, key), 1, limit.Per)
	if err != nil {
		return err
	}
	if n > int64(limit.Max) {
		return TooManyAttempts{RetryAfter: int(max(1, (left+time.Second-1)/time.Second))}
	}
	return nil
}

// Clear forgets the attempts counted for key by Hit or Throttle under name.
func Clear(ctx context.Context, name, key string) error {
	s, err := module.From(ctx)
	if err != nil {
		return err
	}
	return s.store.Forget(ctx, s.limitKey(name, key))
}

// maxLimitKey is the longest key stored as it is. Clients often choose the key,
// such as an email, and must not choose how much memory it takes.
const maxLimitKey = 128

// limitKey quotes name, so that no other name and key give the same result.
func (s *state) limitKey(name, key string) string {
	if len(key) > maxLimitKey {
		sum := sha256.Sum256([]byte(key))
		key = "sha256:" + hex.EncodeToString(sum[:])
	}
	return s.prefix + "limit:" + strconv.Quote(name) + ":" + key
}

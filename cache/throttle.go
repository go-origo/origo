package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// Limit allows Max calls per Per, as a token bucket: a caller may use all Max at
// once, then gets one back every Per/Max. With 60 per minute, whoever spends 60 in
// a moment waits a second for the next one. Refused calls cost nothing, so
// retrying never makes the wait longer.
type Limit struct {
	Max int
	Per time.Duration
}

// interval is how long the limit takes to give one call back.
func (l Limit) interval() time.Duration { return l.Per / time.Duration(l.Max) }

// maxPer keeps the sums of a bucket inside an int64, which Forever would overflow.
const maxPer = 100 * 365 * 24 * time.Hour

func checkLimits(name string, limits []Limit) error {
	if len(limits) == 0 {
		return fmt.Errorf("cache: %q has no limit", name)
	}
	for i, l := range limits {
		if l.Max < 1 || l.Per <= 0 || l.Per > maxPer || l.interval() <= 0 {
			return fmt.Errorf("cache: the limit %q allows %d calls per %s: use at least 1 call, and a duration of at least 1ns per call and at most 100 years", name, l.Max, l.Per)
		}
		if slices.ContainsFunc(limits[:i], func(o Limit) bool { return o.Per == l.Per }) {
			return fmt.Errorf("cache: %q has two limits per %s: use one for each duration", name, l.Per)
		}
	}
	return nil
}

// TooManyAttempts is returned when a limit is used up. HTTP answers 429 with a
// Retry-After header; on every channel the message says how long to wait.
type TooManyAttempts struct {
	core.Limited[TooManyAttempts]
	// RetryAfter is the seconds until the next call is allowed, rounded up.
	RetryAfter int `http:"header=Retry-After"`
}

// Error is the message clients see, such as "too many attempts: retry in 30s".
func (e TooManyAttempts) Error() string {
	return fmt.Sprintf("too many attempts: retry in %s", time.Duration(e.RetryAfter)*time.Second)
}

func tooMany(wait time.Duration) TooManyAttempts {
	return TooManyAttempts{RetryAfter: int((wait + time.Second - 1) / time.Second)}
}

// Throttle returns middleware that lets a call through only within every one of
// limits for its key, and answers the others with TooManyAttempts. A call counts
// against all the limits or, when one refuses it, against none.
//
// key picks what is counted from the input of the middleware, which like any
// middleware input binds headers, body fields or resolvers:
//
//	type caller struct {
//		User auth.User `ext:"auth"`
//	}
//
//	a.With(cache.Throttle("search",
//		func(_ context.Context, in caller) string { return in.User.Name },
//		cache.Limit{Max: 10, Per: time.Second}, cache.Limit{Max: 1000, Per: time.Hour}))
//
// Calls with the same key share a count, including those for which key returns
// "". A nil key counts all calls together. Throttles with the same name share
// their counts, so one limit can cover several commands.
//
// It panics if limits are missing, not positive, or two for the same duration,
// which fails the app at startup. When the store fails, so does the call.
func Throttle[In any](name string, key func(context.Context, In) string, limits ...Limit) func(context.Context, In, core.Next) core.Err[TooManyAttempts] {
	return Cache{}.Throttle(name, key, limits...)
}

// Throttle is the function Throttle with its counts in the store of c.
func (c Cache) Throttle[In any](name string, key func(context.Context, In) string, limits ...Limit) func(context.Context, In, core.Next) core.Err[TooManyAttempts] {
	if err := checkLimits(name, limits); err != nil {
		panic(err.Error())
	}
	limits = slices.Clone(limits)
	return c.ThrottleFunc(name, func(ctx context.Context, in In) (string, []Limit) {
		if key == nil {
			return "", limits
		}
		return key(ctx, in), limits
	})
}

// ThrottleFunc is Throttle for limits that depend on the call, such as the plan of
// the user: limit returns the key to count and its limits.
//
//	cache.ThrottleFunc("api", func(_ context.Context, in caller) (string, []cache.Limit) {
//		return in.User.Team, []cache.Limit{{Max: in.User.Plan.PerMinute, Per: time.Minute}}
//	})
//
// A key keeps what it used when its limit changes. Limits that Throttle would
// reject, none included, fail the call: forgetting a case never lifts the limit.
// It panics if limit is nil, which fails the app at startup.
func ThrottleFunc[In any](name string, limit func(context.Context, In) (key string, limits []Limit)) func(context.Context, In, core.Next) core.Err[TooManyAttempts] {
	return Cache{}.ThrottleFunc(name, limit)
}

// ThrottleFunc is the function ThrottleFunc with its counts in the store of c.
func (c Cache) ThrottleFunc[In any](name string, limit func(context.Context, In) (key string, limits []Limit)) func(context.Context, In, core.Next) core.Err[TooManyAttempts] {
	if limit == nil {
		panic(fmt.Sprintf("cache: %q has no function that returns its limits", name))
	}
	return func(ctx context.Context, in In, next core.Next) core.Err[TooManyAttempts] {
		key, limits := limit(ctx, in)
		if err := c.Hit(ctx, name, key, limits...); err != nil {
			return err
		}
		err := next(ctx)
		return err
	}
}

// limitChecker is a store that can't count a limit in every ctx, as cache/database in a
// transaction of SQLite.
type limitChecker interface {
	CheckLimit(ctx context.Context) error
}

// hitTries is how many times Hit tries again when other calls for the same key
// keep getting in first.
const hitTries = 100

// Hit counts one call for key within every one of limits, or returns
// TooManyAttempts and counts nothing. Use it where the middleware does not fit,
// such as a login that must count only failures: Hit before checking the
// password, then Clear once it is right. Counting first is what stops a burst of
// parallel guesses.
func Hit(ctx context.Context, name, key string, limits ...Limit) error {
	return Cache{}.Hit(ctx, name, key, limits...)
}

// Hit is the function Hit with its counts in the store of c.
func (c Cache) Hit(ctx context.Context, name, key string, limits ...Limit) error {
	s, err := c.state(ctx)
	if err != nil {
		return err
	}
	if err := checkLimits(name, limits); err != nil {
		return err
	}
	if err := s.checkLimit(ctx); err != nil {
		return err
	}
	status, err := s.count(ctx, name, key, limits)
	if err != nil {
		return err
	}
	if status.Limit.Max > 0 { // a Limiter without TakeStatus reports the wait alone
		setLimitHeaders(ctx, status)
	}
	if status.Wait > 0 {
		return tooMany(status.Wait)
	}
	return nil
}

// checkLimit fails if a store that may count the limit can't in ctx. The stores of a
// failover are all asked, or a call would fail only while the first one is down.
func (s *state) checkLimit(ctx context.Context) error {
	switch store := s.store.(type) {
	case *failover:
		for _, m := range store.members {
			if err := m.state.checkLimit(ctx); err != nil {
				return err
			}
		}
	case limitChecker:
		return store.CheckLimit(ctx)
	}
	return nil
}

// count counts one call in the store of s, or none and returns the wait.
func (s *state) count(ctx context.Context, name, key string, limits []Limit) (LimitStatus, error) {
	storeKey := s.limitKey(name, key)
	switch store := s.store.(type) {
	case *failover:
		// Each member counts in its own way, all in one store.
		return store.attempt(ctx, func(m *state) (LimitStatus, error) { return m.count(ctx, name, key, limits) })
	case StatusLimiter:
		return store.TakeStatus(ctx, storeKey, limits)
	case Limiter:
		wait, err := store.Take(ctx, storeKey, limits)
		return LimitStatus{Wait: wait}, err
	}
	for lost := range hitTries {
		old, ok, err := s.store.Get(ctx, storeKey)
		if err != nil {
			return LimitStatus{}, err
		}
		var buckets []bucket
		if !ok {
			old = nil
		} else if err := channel.UnmarshalJSON(old, &buckets); err != nil {
			return LimitStatus{}, fmt.Errorf("cache: decode the count of %q: %w", name, err)
		}
		now := s.now(ctx).UnixNano()
		buckets, wait := take(buckets, limits, now)
		if wait > 0 {
			return quota(buckets, limits, now, true), nil
		}
		value, err := channel.MarshalJSON(buckets)
		if err != nil {
			return LimitStatus{}, err
		}
		done, err := s.store.CompareAndSwap(ctx, storeKey, old, value, lifetime(buckets, now))
		if err != nil {
			return LimitStatus{}, err
		}
		if done {
			return quota(buckets, limits, now, false), nil
		}
		if err := backOff(ctx, lost); err != nil {
			return LimitStatus{}, err
		}
	}
	return LimitStatus{}, errBusy
}

func setLimitHeaders(ctx context.Context, status LimitStatus) {
	core.SetResponseHeader(ctx, "X-RateLimit-Limit", strconv.Itoa(status.Limit.Max))
	core.SetResponseHeader(ctx, "X-RateLimit-Remaining", strconv.Itoa(status.Remaining))
	reset := status.Reset.Unix()
	if status.Reset.Nanosecond() != 0 {
		reset++
	}
	core.SetResponseHeader(ctx, "X-RateLimit-Reset", strconv.FormatInt(reset, 10))
}

func quota(buckets []bucket, limits []Limit, now int64, refused bool) LimitStatus {
	var result LimitStatus
	var bestWait time.Duration
	for _, l := range limits {
		i := slices.IndexFunc(buckets, func(b bucket) bool { return b.Per == int64(l.Per) })
		full := buckets[i].Full
		wait := time.Duration(full-now) - l.Per
		remaining := max(0, l.Max-int((full-now+int64(l.interval())-1)/int64(l.interval())))
		if refused && wait <= 0 {
			continue
		}
		if refused {
			full -= int64(l.interval())
		}
		reset := time.Unix(0, full)
		if result.Limit.Max == 0 || (refused && wait > bestWait) || (!refused && (remaining < result.Remaining || (remaining == result.Remaining && reset.After(result.Reset)))) {
			result = LimitStatus{Limit: l, Remaining: remaining, Reset: reset, Wait: max(0, wait)}
			bestWait = wait
		}
	}
	return result
}

var errBusy = errors.New("cache: the count of a limit kept changing while it was updated")

// bucket is what a key used of its limit for one duration. Full is when, in Unix
// nanoseconds, nothing will be used any more: each call moves it one interval
// later, and is allowed while that is at most Per away. All the buckets of a key
// are one value in the store, so one swap counts a call in every limit.
type bucket struct {
	Per  int64 `json:"per"`
	Full int64 `json:"full"`
}

// take counts a call at now in the bucket of each limit and returns the new
// buckets, which reuse the array of the old ones, and the longest wait when some
// limit refuses it: the buckets then must not be stored.
func take(buckets []bucket, limits []Limit, now int64) ([]bucket, time.Duration) {
	buckets = slices.DeleteFunc(buckets, func(b bucket) bool { return b.Full <= now })
	var wait time.Duration
	for _, l := range limits {
		i := slices.IndexFunc(buckets, func(b bucket) bool { return b.Per == int64(l.Per) })
		if i < 0 {
			i = len(buckets)
			buckets = append(buckets, bucket{Per: int64(l.Per), Full: now})
		}
		buckets[i].Full += int64(l.interval())
		wait = max(wait, time.Duration(buckets[i].Full-now)-l.Per)
	}
	return buckets, wait
}

// lifetime is how long buckets mean something: full ones are the same as none.
func lifetime(buckets []bucket, now int64) time.Duration {
	var last int64
	for _, b := range buckets {
		last = max(last, b.Full)
	}
	return time.Duration(last - now)
}

// backOff waits a random time that grows with the races lost, so that calls that
// collide spread out.
func backOff(ctx context.Context, lost int) error {
	timer := time.NewTimer(rand.N(50 * time.Microsecond << min(lost, 10))) //nolint:gosec // G404: jitter, not a secret
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Clear forgets the calls counted for key under name, in every limit.
func Clear(ctx context.Context, name, key string) error {
	return Cache{}.Clear(ctx, name, key)
}

// Clear is the function Clear on the store of c.
func (c Cache) Clear(ctx context.Context, name, key string) error {
	s, err := c.state(ctx)
	if err != nil {
		return err
	}
	return s.store.Forget(ctx, s.limitKey(name, key))
}

// maxLimitKey is the longest key stored as it is. Clients often choose the key,
// such as an email, and must not choose how much memory it takes.
const maxLimitKey = 128

// limitKey quotes name, so that no other name and key give the same result. What
// follows the name tells a hash from a key, or a client could send the hash of
// someone's long key and use up their limit.
func (s *state) limitKey(name, key string) string {
	if len(key) > maxLimitKey {
		sum := sha256.Sum256([]byte(key))
		key = "#" + hex.EncodeToString(sum[:])
	} else {
		key = ":" + key
	}
	return s.prefix + "limit:" + strconv.Quote(name) + key
}

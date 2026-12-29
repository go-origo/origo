// Package redis is the Redis driver of origo/cache, on go-redis. Every instance of
// an app that uses the same server shares values, locks and limits:
//
//	import _ "github.com/go-origo/origo/cache/redis" // in bootstrap
//
// with CACHE_DRIVER=redis and CACHE_URL=redis://user:password@host:6379/1, or
// rediss:// for TLS. The query takes the options of go-redis's ParseURL, such as
// pool_size. The first command that uses the cache connects.
//
// A failover moves on once a call failed, which takes up to 25 seconds with the timeouts
// of go-redis. Set shorter ones for a server that can't be reached and for one that stops
// answering:
//
//	CACHE_URL=redis://cache:6379?dial_timeout=1s&dialer_retries=1&read_timeout=1s
//
// It needs Redis 5 or later, or Valkey. For a cluster or Sentinel, pass your client to
// NewStore.
//
// It is a separate module, so that go-redis stays out of apps that do not use it.
package redis

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/go-origo/origo/cache"
)

// Driver connects origo/cache to Redis.
var Driver = cache.RegisterDriver(cache.Driver{Name: "redis", Open: open, Validate: validate})

func parse(url string) (*goredis.Options, error) {
	if url == "" {
		return nil, errors.New("redis: the URL is not set: use redis://user:password@host:6379/0, or rediss:// for TLS")
	}
	opts, err := goredis.ParseURL(url)
	if err != nil {
		// go-redis's message can quote the URL, password included.
		return nil, errors.New("redis: invalid URL: use redis://user:password@host:6379/0, or rediss:// for TLS")
	}
	return opts, nil
}

func validate(url string) error {
	_, err := parse(url)
	return err
}

func open(url string) (cache.Store, error) {
	opts, err := parse(url)
	if err != nil {
		return nil, err
	}
	// A command that timed out may have run. Sent again, a lock it took would look
	// taken by someone else, and a call would count twice.
	if opts.MaxRetries == 0 {
		opts.MaxRetries = -1
	}
	opts.ContextTimeoutEnabled = true
	client := goredis.NewClient(opts)
	return &closingStore{Store: NewStore(client), client: client}, nil
}

// closingStore owns its client, which the app closes when it stops.
type closingStore struct {
	*Store
	client *goredis.Client
}

// Close closes the connections of the store.
func (s *closingStore) Close() error { return s.client.Close() }

// Store is a cache.Store on a Redis server. It is a cache.Limiter too.
type Store struct{ client goredis.UniversalClient }

var _ cache.Limiter = (*Store)(nil)

// NewStore returns a store on a client of yours, for cache.Config.Store. You close
// the client, after the app has stopped. Set its MaxRetries to -1: a command sent
// twice can count a call twice, or lose a lock until its ttl ends.
func NewStore(client goredis.UniversalClient) *Store { return &Store{client: client} }

// millis is ttl in the unit Redis expires keys with, rounded up so that a key never
// lives less than asked. 0 means no expiry.
func millis(ttl time.Duration) int64 {
	if ttl == cache.Forever {
		return 0
	}
	return int64((ttl-1)/time.Millisecond) + 1
}

// set is the Lua function that the scripts store a value with.
const set = `
local function set(key, value, ttl)
	if ttl == '0' then
		redis.call('SET', key, value)
	else
		redis.call('SET', key, value, 'PX', ttl)
	end
end
`

// Get implements cache.Store.
func (s *Store) Get(ctx context.Context, key string) ([]byte, bool, error) {
	value, err := s.client.Get(ctx, key).Bytes()
	if errors.Is(err, goredis.Nil) {
		return nil, false, nil
	}
	return value, err == nil, err
}

// Put implements cache.Store.
func (s *Store) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	return s.client.Set(ctx, key, value, time.Duration(millis(ttl))*time.Millisecond).Err()
}

var compareAndSwap = goredis.NewScript(set + `
local current = redis.call('GET', KEYS[1])
if ARGV[1] == 'missing' then
	if current then return 0 end
elseif current ~= ARGV[2] then
	return 0
end
set(KEYS[1], ARGV[3], ARGV[4])
return 1
`)

// CompareAndSwap implements cache.Store.
func (s *Store) CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	state := "present"
	if old == nil {
		state = "missing"
	}
	return compareAndSwap.Run(ctx, s.client, []string{key}, state, old, value, millis(ttl)).Bool()
}

// GET reads the result because a Lua number can't hold every int64.
var increment = goredis.NewScript(set + `
if redis.call('EXISTS', KEYS[1]) == 0 then
	set(KEYS[1], '0', ARGV[2])
end
redis.call('INCRBY', KEYS[1], ARGV[1])
return redis.call('GET', KEYS[1])
`)

// Increment implements cache.Store.
func (s *Store) Increment(ctx context.Context, key string, by int64, ttl time.Duration) (int64, error) {
	n, err := increment.Run(ctx, s.client, []string{key}, strconv.FormatInt(by, 10), millis(ttl)).Int64()
	if err != nil && (strings.Contains(err.Error(), "not an integer") || strings.Contains(err.Error(), "would overflow")) {
		return 0, cache.ErrNotInteger
	}
	return n, err
}

// Forget implements cache.Store.
func (s *Store) Forget(ctx context.Context, key string) error {
	return s.client.Del(ctx, key).Err()
}

var forgetIf = goredis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
	return redis.call('DEL', KEYS[1])
end
return 0
`)

// ForgetIf implements cache.Store.
func (s *Store) ForgetIf(ctx context.Context, key string, value []byte) (bool, error) {
	return forgetIf.Run(ctx, s.client, []string{key}, value).Bool()
}

// take is the token bucket of cache.Limit in one step, on the clock of the server.
//
// The hash holds, for each duration in nanoseconds, the microseconds of it that
// calls used, as of the time in "at". What was used drains with the clock, and a
// call adds its share, Per/Max. Keeping what was used and not a date keeps the
// numbers small: a Lua number can't hold today's date in nanoseconds exactly. The
// half microsecond absorbs the rounding of Per/Max.
var take = goredis.NewScript(`
local time = redis.call('TIME')
local now = time[1] * 1000000 + time[2]
local used, at = {}, now
local stored = redis.call('HGETALL', KEYS[1])
for i = 1, #stored, 2 do
	if stored[i] == 'at' then
		at = tonumber(stored[i + 1])
	else
		used[stored[i]] = tonumber(stored[i + 1])
	end
end
local passed = math.max(0, now - at)
for per, amount in pairs(used) do
	used[per] = math.max(0, amount - passed)
end
local wait, chosen, remaining, reset = 0, 0, 0, 0
for i = 1, #ARGV, 2 do
	local per = tonumber(ARGV[i]) / 1000
	local amount = (used[ARGV[i]] or 0) + per / tonumber(ARGV[i + 1])
	used[ARGV[i]] = amount
	local w = amount - per
 local rem = math.max(0, tonumber(ARGV[i + 1]) - math.ceil(amount / (per / tonumber(ARGV[i + 1])) - 0.000000001))
 if w > 0.5 then
  if chosen == 0 or w > wait then chosen, remaining, reset = i, 0, amount - per / tonumber(ARGV[i + 1]) end
  wait = math.max(wait, w)
 elseif wait <= 0.5 and (chosen == 0 or rem < remaining or (rem == remaining and amount > reset)) then
  chosen, remaining, reset = i, rem, amount
 end
end
if wait > 0.5 then
	return {math.ceil(wait), chosen, remaining, math.ceil((now + reset) / 1000000)}
end
local fields, longest = {'at', string.format('%.0f', now)}, 0
for per, amount in pairs(used) do
	if amount > 0 then
		fields[#fields + 1] = per
		fields[#fields + 1] = string.format('%.17g', amount)
		longest = math.max(longest, amount)
	end
end
redis.call('DEL', KEYS[1])
redis.call('HSET', KEYS[1], unpack(fields))
redis.call('PEXPIRE', KEYS[1], string.format('%.0f', math.ceil(longest / 1000)))
return {0, chosen, remaining, math.ceil((now + reset) / 1000000)}
`)

// Take implements cache.Limiter. cache.Config.Now does not move its clock.
func (s *Store) Take(ctx context.Context, key string, limits []cache.Limit) (time.Duration, error) {
	status, err := s.TakeStatus(ctx, key, limits)
	return status.Wait, err
}

// TakeStatus implements cache.StatusLimiter using the Redis server clock.
func (s *Store) TakeStatus(ctx context.Context, key string, limits []cache.Limit) (cache.LimitStatus, error) {
	args := make([]any, 0, 2*len(limits))
	for _, l := range limits {
		args = append(args, int64(l.Per), l.Max)
	}
	values, err := take.Run(ctx, s.client, []string{key}, args...).Int64Slice()
	if err != nil {
		return cache.LimitStatus{}, err
	}
	if len(values) != 4 || values[1] < 1 || values[1]%2 == 0 {
		return cache.LimitStatus{}, errors.New("redis: unexpected rate-limit script response")
	}
	idx := int((values[1] - 1) / 2)
	if idx >= len(limits) {
		return cache.LimitStatus{}, errors.New("redis: unexpected rate-limit script response")
	}
	return cache.LimitStatus{Limit: limits[idx], Remaining: int(values[2]), Reset: time.Unix(values[3], 0), Wait: time.Duration(values[0]) * time.Microsecond}, nil
}

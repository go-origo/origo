package cache

import (
	"bytes"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

// Store keeps the bytes behind the package functions. Each method is atomic, also
// between the processes that share the store: limits and locks rely on it.
//
// A key is any string, of any length and not always valid UTF-8, since clients often
// choose part of it. A ttl is always positive; Forever means no expiry. An expired key is the same
// as a missing one. Neither side modifies a value after passing it on.
type Store interface {
	// Get returns the value of key and whether there is one.
	Get(ctx context.Context, key string) ([]byte, bool, error)
	// Put sets key to value for ttl.
	Put(ctx context.Context, key string, value []byte, ttl time.Duration) error
	// CompareAndSwap sets key to value for ttl only if key holds old, or only if key
	// is missing when old is nil, and reports whether it did.
	CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error)
	// Increment adds by to the decimal integer in key and returns the result. A
	// missing key counts as 0 and gets ttl; an existing one keeps its expiry. It
	// returns ErrNotInteger when it can't add.
	Increment(ctx context.Context, key string, by int64, ttl time.Duration) (int64, error)
	// Forget removes key, if present.
	Forget(ctx context.Context, key string) error
	// ForgetIf removes key only if it holds value, and reports whether it did.
	ForgetIf(ctx context.Context, key string, value []byte) (bool, error)
}

// Limiter is a Store that counts limits by itself, in one step and on a clock its
// users share. Without it, Hit reads the count and swaps it, and tries again when
// another call got in first.
type Limiter interface {
	Store
	// Take counts one call for key in every one of limits and returns 0 or, when
	// some limit refuses it, counts nothing and returns the longest wait. Limits are
	// valid and have distinct durations. Forget removes the count.
	Take(ctx context.Context, key string, limits []Limit) (time.Duration, error)
}

// LimitStatus describes the limit selected for a call. Reset is the time at
// which its bucket will be fully refilled; Wait is positive when refused.
type LimitStatus struct {
	Limit     Limit
	Remaining int
	Reset     time.Time
	Wait      time.Duration
}

// StatusLimiter optionally reports quota information along with an atomic take.
type StatusLimiter interface {
	Limiter
	TakeStatus(ctx context.Context, key string, limits []Limit) (LimitStatus, error)
}

// DefaultMaxEntries is how many entries the memory driver holds unless
// Config.MaxEntries says otherwise.
const DefaultMaxEntries = 100_000

// ErrFull is returned for a new key when the memory driver holds Config.MaxEntries
// entries and none of them may be dropped.
var ErrFull = errors.New("cache: the memory store is full: raise CACHE_MAX_ENTRIES or use a shared store")

// memory is the Memory driver. It has no goroutine: each write also drops a few
// expired entries, soonest expiry first, so they can't pile up.
//
// It holds at most limit entries, since clients often choose the keys. When full,
// a new key takes the place of the value written by Put that expires first: a
// cache may forget a value. Locks, limits, counters and what Add stored are never
// dropped, or filling the store would lift them: with nothing else left to drop,
// a new key fails with ErrFull.
type memory struct {
	now   func(context.Context) time.Time
	limit int

	mu      sync.Mutex
	entries map[string]*entry
	expiry  [2]expiryHeap // indexed by kept, then puts
}

// The heaps of memory.expiry.
const (
	kept = iota // written by CompareAndSwap, Increment or TakeStatus
	puts        // written by Put: may be dropped to make room
)

type entry struct {
	key     string
	value   []byte   // nil while buckets has the count of a limit
	buckets []bucket // of TakeStatus, which changes them in place: never hand them out
	expires time.Time
	kind    int // kept or puts
	index   int // in memory.expiry[kind]
}

// bytes returns the value of e. The count of a limit reads as what Hit writes to a store
// that is no Limiter, so the methods of Store see one value, whoever counted.
func (e *entry) bytes() []byte {
	if e.buckets == nil {
		return e.value
	}
	value, _ := channel.MarshalJSON(e.buckets) // integers always encode
	return value
}

// count returns the buckets of e, which are still its own unless Hit wrote them as a value.
func (e *entry) count() ([]bucket, error) {
	if e.buckets != nil {
		return e.buckets, nil
	}
	var buckets []bucket
	if err := channel.UnmarshalJSON(e.value, &buckets); err != nil {
		return nil, fmt.Errorf("cache: decode the count of a limit: %w", err)
	}
	return buckets, nil
}

// sweepPerWrite must exceed the one entry a write can add, or a backlog of
// expired entries would never shrink.
const sweepPerWrite = 4

// NewMemoryStore returns a store like the memory driver's, for up to DefaultMaxEntries
// entries: for Config.Store and StoreConfig.Store in tests, as cachetest.Isolate does. A
// nil now is the app's clock, as for Config.Now. The store counts limits on that clock too.
func NewMemoryStore(now func() time.Time) Store { return newMemory(clockOf(now), DefaultMaxEntries) }

func newMemory(now func(context.Context) time.Time, limit int) *memory {
	return &memory{now: now, limit: limit, entries: map[string]*entry{}}
}

// live returns the entry of key unless it expired. m.mu is held.
func (m *memory) live(key string, now time.Time) *entry {
	e := m.entries[key]
	if e == nil || !now.Before(e.expires) {
		return nil
	}
	return e
}

// set replaces the entry of key. m.mu is held.
func (m *memory) set(key string, value []byte, now time.Time, ttl time.Duration, kind int) error {
	e, err := m.hold(key, now, ttl, kind)
	if err != nil {
		return err
	}
	e.value, e.buckets = value, nil
	return nil
}

// hold returns the entry of key, a new one if there is none, kept for ttl from now on.
// The caller sets what it holds. m.mu is held.
func (m *memory) hold(key string, now time.Time, ttl time.Duration, kind int) (*entry, error) {
	m.sweep(now)
	// Forever needs no case of its own: it is 292 years.
	expires := now.Add(ttl)
	if e := m.entries[key]; e != nil {
		e.expires = expires
		if e.kind == kind {
			heap.Fix(&m.expiry[kind], e.index)
		} else {
			heap.Remove(&m.expiry[e.kind], e.index)
			e.kind = kind
			heap.Push(&m.expiry[kind], e)
		}
		return e, nil
	}
	if len(m.entries) >= m.limit {
		// The sweep stops early, so an expired entry may be left in either heap.
		switch {
		case len(m.expiry[kept]) > 0 && !now.Before(m.expiry[kept][0].expires):
			m.remove(m.expiry[kept][0])
		case len(m.expiry[puts]) > 0:
			m.remove(m.expiry[puts][0])
		default:
			return nil, ErrFull
		}
	}
	e := &entry{key: key, expires: expires, kind: kind}
	m.entries[key] = e
	heap.Push(&m.expiry[kind], e)
	return e, nil
}

// sweep drops up to sweepPerWrite expired entries. m.mu is held.
func (m *memory) sweep(now time.Time) {
	left := sweepPerWrite
	for _, h := range []*expiryHeap{&m.expiry[kept], &m.expiry[puts]} {
		for ; left > 0 && len(*h) > 0 && !now.Before((*h)[0].expires); left-- {
			m.remove((*h)[0])
		}
	}
}

// remove drops e. m.mu is held.
func (m *memory) remove(e *entry) {
	heap.Remove(&m.expiry[e.kind], e.index)
	delete(m.entries, e.key)
}

func (m *memory) Get(ctx context.Context, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.live(key, m.now(ctx)); e != nil {
		return e.bytes(), true, nil
	}
	return nil, false, nil
}

func (m *memory) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.set(key, value, m.now(ctx), ttl, puts)
}

func (m *memory) CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now(ctx)
	e := m.live(key, now)
	if (e == nil) != (old == nil) || (e != nil && !bytes.Equal(e.bytes(), old)) {
		return false, nil
	}
	if err := m.set(key, value, now, ttl, kept); err != nil {
		return false, err
	}
	return true, nil
}

func (m *memory) Increment(ctx context.Context, key string, by int64, ttl time.Duration) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now(ctx)
	e := m.live(key, now)
	if e == nil {
		if err := m.set(key, strconv.AppendInt(nil, by, 10), now, ttl, kept); err != nil {
			return 0, err
		}
		return by, nil
	}
	n, err := add(e.bytes(), by)
	if err != nil {
		return 0, err
	}
	// A new slice: Get may have handed out the old one.
	e.value = strconv.AppendInt(nil, n, 10)
	if e.kind != kept { // a counter from now on, even if Put started it
		heap.Remove(&m.expiry[e.kind], e.index)
		e.kind = kept
		heap.Push(&m.expiry[kept], e)
	}
	return n, nil
}

func (m *memory) Forget(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.entries[key]; e != nil {
		m.remove(e)
	}
	return nil
}

func (m *memory) ForgetIf(ctx context.Context, key string, value []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.live(key, m.now(ctx))
	if e == nil || !bytes.Equal(e.bytes(), value) {
		return false, nil
	}
	m.remove(e)
	return true, nil
}

var _ StatusLimiter = (*memory)(nil)

func (m *memory) Take(ctx context.Context, key string, limits []Limit) (time.Duration, error) {
	status, err := m.TakeStatus(ctx, key, limits)
	return status.Wait, err
}

// TakeStatus counts under the lock. Hit could do the same with Get and CompareAndSwap, but
// calls for one key would keep getting in each other's way, and a count that is used up
// for less time than that takes, as with 1e9 calls an hour, would expire in between.
func (m *memory) TakeStatus(ctx context.Context, key string, limits []Limit) (LimitStatus, error) {
	if err := ctx.Err(); err != nil {
		return LimitStatus{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return LimitStatus{}, err
	}
	now := m.now(ctx)
	// A copy, since a refused call changes nothing. The array keeps it off the heap.
	var few [4]bucket
	buckets := few[:0]
	if e := m.live(key, now); e != nil {
		count, err := e.count()
		if err != nil {
			return LimitStatus{}, err
		}
		buckets = append(buckets, count...)
	}
	nano := now.UnixNano()
	buckets, wait := take(buckets, limits, nano)
	if wait > 0 {
		return quota(buckets, limits, nano, true), nil
	}
	e, err := m.hold(key, now, lifetime(buckets, nano), kept)
	if err != nil {
		return LimitStatus{}, err
	}
	e.value, e.buckets = nil, append(e.buckets[:0], buckets...)
	return quota(buckets, limits, nano, false), nil
}

// expiryHeap implements heap.Interface with the soonest expiry first.
type expiryHeap []*entry

func (h expiryHeap) Len() int           { return len(h) }
func (h expiryHeap) Less(i, j int) bool { return h[i].expires.Before(h[j].expires) }
func (h expiryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index, h[j].index = i, j
}

func (h *expiryHeap) Push(x any) {
	e := x.(*entry)
	e.index = len(*h)
	*h = append(*h, e)
}

func (h *expiryHeap) Pop() any {
	old := *h
	e := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	return e
}

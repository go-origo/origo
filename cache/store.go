package cache

import (
	"bytes"
	"container/heap"
	"context"
	"strconv"
	"sync"
	"time"
)

// Store keeps the bytes behind the package functions. Each method is atomic, also
// between the processes that share the store: limits and locks rely on it.
//
// A ttl is always positive; Forever means no expiry. An expired key is the same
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

// memory is the Memory driver. It has no goroutine: each write also drops a few
// expired entries, soonest expiry first, so they can't pile up.
type memory struct {
	now func() time.Time

	mu      sync.Mutex
	entries map[string]*entry
	expiry  expiryHeap
}

type entry struct {
	key     string
	value   []byte
	expires time.Time
	index   int // in memory.expiry
}

// sweepPerWrite must exceed the one entry a write can add, or a backlog of
// expired entries would never shrink.
const sweepPerWrite = 4

func newMemory(now func() time.Time) *memory {
	return &memory{now: now, entries: map[string]*entry{}}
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
func (m *memory) set(key string, value []byte, now time.Time, ttl time.Duration) {
	for range sweepPerWrite {
		if len(m.expiry) == 0 || now.Before(m.expiry[0].expires) {
			break
		}
		m.remove(m.expiry[0])
	}
	// Forever needs no case of its own: it is 292 years.
	expires := now.Add(ttl)
	if e := m.entries[key]; e != nil {
		e.value, e.expires = value, expires
		heap.Fix(&m.expiry, e.index)
		return
	}
	e := &entry{key: key, value: value, expires: expires}
	m.entries[key] = e
	heap.Push(&m.expiry, e)
}

// remove drops e. m.mu is held.
func (m *memory) remove(e *entry) {
	heap.Remove(&m.expiry, e.index)
	delete(m.entries, e.key)
}

func (m *memory) Get(_ context.Context, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.live(key, m.now()); e != nil {
		return e.value, true, nil
	}
	return nil, false, nil
}

func (m *memory) Put(_ context.Context, key string, value []byte, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.set(key, value, m.now(), ttl)
	return nil
}

func (m *memory) CompareAndSwap(_ context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	e := m.live(key, now)
	if (e == nil) != (old == nil) || (e != nil && !bytes.Equal(e.value, old)) {
		return false, nil
	}
	m.set(key, value, now, ttl)
	return true, nil
}

func (m *memory) Increment(_ context.Context, key string, by int64, ttl time.Duration) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	e := m.live(key, now)
	if e == nil {
		m.set(key, strconv.AppendInt(nil, by, 10), now, ttl)
		return by, nil
	}
	n, err := add(e.value, by)
	if err != nil {
		return 0, err
	}
	// A new slice: Get may have handed out the old one.
	e.value = strconv.AppendInt(nil, n, 10)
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

func (m *memory) ForgetIf(_ context.Context, key string, value []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.live(key, m.now())
	if e == nil || !bytes.Equal(e.value, value) {
		return false, nil
	}
	m.remove(e)
	return true, nil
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

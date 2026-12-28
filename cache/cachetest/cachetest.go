// Package cachetest helps to test apps and stores of origo/cache.
//
// Isolate gives an app memory stores that a test can make fail by name.
//
// Run checks that a cache.Store keeps the contract that the cache package relies on. A
// driver or a store of your own runs it in a test:
//
//	func TestStore(t *testing.T) {
//		cachetest.Run(t, func(t *testing.T) cache.Store { return newStore(t) })
//	}
package cachetest

import (
	"crypto/rand"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo/cache"
)

// short is a ttl the tests wait for, long one that never ends during a test.
const (
	short = 150 * time.Millisecond
	long  = time.Hour
)

// Run tests the store open returns, which each subtest calls once. Stores may
// share a server: the keys of a run are its own. A cache.Limiter is tested too.
func Run(t *testing.T, open func(t *testing.T) cache.Store) {
	t.Helper()
	prefix := "cachetest:" + strconv.FormatInt(time.Now().UnixNano(), 36) + ":"
	for _, test := range []struct {
		name string
		run  func(t *testing.T, s cache.Store, key string)
	}{
		{"Values", values},
		{"Keys", keys},
		{"Expiry", expiry},
		{"CompareAndSwap", compareAndSwap},
		{"Increment", increment},
		{"IncrementExpiry", incrementExpiry},
		{"ForgetIf", forgetIf},
		{"OneWinner", oneWinner},
		{"Limiter", limiter},
		{"LimiterConcurrent", limiterConcurrent},
	} {
		t.Run(test.name, func(t *testing.T) { test.run(t, open(t), prefix+test.name) })
	}
}

// want fails the test unless key holds value, or is missing when value is "".
func want(t *testing.T, s cache.Store, key, value string) {
	t.Helper()
	got, ok, err := s.Get(t.Context(), key)
	if err != nil || ok != (value != "") || string(got) != value {
		t.Errorf("Get(%s) = %q, %v, %v, want %q", key, got, ok, err, value)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func values(t *testing.T, s cache.Store, key string) {
	ctx := t.Context()
	want(t, s, key, "")
	must(t, s.Forget(ctx, key))
	binary := "\x00\xff {\"a\":\"è\"}\r\n" + strings.Repeat("x", 1<<16)
	for _, v := range []string{"1", binary, "2"} {
		must(t, s.Put(ctx, key, []byte(v), long))
		want(t, s, key, v)
	}
	want(t, s, key+"2", "")
	must(t, s.Forget(ctx, key))
	want(t, s, key, "")
}

// keys uses the keys a client can send, in every method: a store that refused one would
// look broken to a failover.
func keys(t *testing.T, s cache.Store, key string) {
	ctx := t.Context()
	var long12k strings.Builder
	for long12k.Len() < 12_000 {
		long12k.WriteString(rand.Text()) // does not compress
	}
	all := []string{key, key + "\x00", key + "\xff", key + "\xfe", key + long12k.String(), key + long12k.String() + "2"}
	for i, k := range all {
		if done, err := s.CompareAndSwap(ctx, k, nil, []byte(strconv.Itoa(i)), long); !done || err != nil {
			t.Fatalf("CompareAndSwap(%.60q) = %v, %v, want it done", k, done, err)
		}
	}
	for i, k := range all {
		n := int64(i) + 10
		if got, err := s.Increment(ctx, k, 10, long); got != n || err != nil {
			t.Errorf("Increment(%.60q) = %d, %v, want %d: another key changed it", k, got, err, n)
		}
		if done, err := s.ForgetIf(ctx, k, []byte(strconv.FormatInt(n, 10))); !done || err != nil {
			t.Errorf("ForgetIf(%.60q) = %v, %v", k, done, err)
		}
		must(t, s.Put(ctx, k, []byte("a"), long))
		must(t, s.Forget(ctx, k))
		if _, ok, err := s.Get(ctx, k); ok || err != nil {
			t.Errorf("Get(%.60q) after Forget = %v, %v", k, ok, err)
		}
	}
}

func expiry(t *testing.T, s cache.Store, key string) {
	ctx := t.Context()
	must(t, s.Put(ctx, key+":short", []byte("a"), short))
	must(t, s.Put(ctx, key+":tiny", []byte("a"), 1)) // a ttl is never rounded to none
	must(t, s.Put(ctx, key+":forever", []byte("a"), cache.Forever))
	must(t, s.Put(ctx, key+":longer", []byte("a"), short))
	must(t, s.Put(ctx, key+":longer", []byte("b"), cache.Forever)) // a new ttl replaces the old one
	want(t, s, key+":short", "a")
	time.Sleep(short + 50*time.Millisecond)
	want(t, s, key+":short", "")
	want(t, s, key+":tiny", "")
	want(t, s, key+":forever", "a")
	want(t, s, key+":longer", "b")
	must(t, s.Forget(ctx, key+":forever"))
	must(t, s.Forget(ctx, key+":longer"))
}

func compareAndSwap(t *testing.T, s cache.Store, key string) {
	ctx := t.Context()
	for i, step := range []struct {
		old, value string // an empty old means a missing key
		ttl        time.Duration
		done       bool
		then       string
	}{
		{"a", "b", long, false, ""},
		{"", "a", long, true, "a"},
		{"", "b", long, false, "a"},
		{"b", "c", long, false, "a"},
		{"a", "b", cache.Forever, true, "b"},
		{"b", "c", short, true, "c"},
	} {
		var old []byte
		if step.old != "" {
			old = []byte(step.old)
		}
		done, err := s.CompareAndSwap(ctx, key, old, []byte(step.value), step.ttl)
		if done != step.done || err != nil {
			t.Errorf("step %d: CompareAndSwap(%q, %q) = %v, %v, want %v", i, step.old, step.value, done, err, step.done)
		}
		want(t, s, key, step.then)
	}
	time.Sleep(short + 50*time.Millisecond)
	if done, err := s.CompareAndSwap(ctx, key, []byte("c"), []byte("d"), long); done || err != nil {
		t.Errorf("swapped an expired value: %v, %v", done, err)
	}
	if done, err := s.CompareAndSwap(ctx, key, nil, []byte("d"), short); !done || err != nil {
		t.Errorf("an expired value still counts as present: %v, %v", done, err)
	}
}

func increment(t *testing.T, s cache.Store, key string) {
	ctx := t.Context()
	for _, step := range []struct{ by, want int64 }{{5, 5}, {-7, -2}, {0, -2}, {1 << 60, 1<<60 - 2}, {1, 1<<60 - 1}} {
		if n, err := s.Increment(ctx, key, step.by, long); n != step.want || err != nil {
			t.Errorf("Increment(%d) = %d, %v, want %d", step.by, n, err, step.want)
		}
	}
	want(t, s, key, strconv.FormatInt(1<<60-1, 10))
	must(t, s.Put(ctx, key, []byte("41"), long))
	if n, err := s.Increment(ctx, key, 1, long); n != 42 || err != nil {
		t.Errorf("Increment of a stored 41 = %d, %v", n, err)
	}
	for _, v := range []string{`"x"`, "1.5", strconv.Itoa(math.MaxInt64)} {
		must(t, s.Put(ctx, key, []byte(v), long))
		if _, err := s.Increment(ctx, key, 1, long); !errors.Is(err, cache.ErrNotInteger) {
			t.Errorf("Increment of %s = %v, want ErrNotInteger", v, err)
		}
		want(t, s, key, v)
	}
	must(t, s.Forget(ctx, key))
}

func incrementExpiry(t *testing.T, s cache.Store, key string) {
	ctx := t.Context()
	_, err := s.Increment(ctx, key, 1, short)
	must(t, err)
	_, err = s.Increment(ctx, key, 1, long) // keeps the first ttl
	must(t, err)
	time.Sleep(short + 50*time.Millisecond)
	if n, err := s.Increment(ctx, key, 1, short); n != 1 || err != nil {
		t.Errorf("Increment after the first ttl = %d, %v, want a new counter", n, err)
	}
}

func forgetIf(t *testing.T, s cache.Store, key string) {
	ctx := t.Context()
	must(t, s.Put(ctx, key, []byte("a"), short))
	for _, step := range []struct {
		value string
		done  bool
		then  string
	}{{"b", false, "a"}, {"a", true, ""}, {"a", false, ""}} {
		if done, err := s.ForgetIf(ctx, key, []byte(step.value)); done != step.done || err != nil {
			t.Errorf("ForgetIf(%q) = %v, %v, want %v", step.value, done, err, step.done)
		}
		want(t, s, key, step.then)
	}
}

func oneWinner(t *testing.T, s cache.Store, key string) {
	ctx := t.Context()
	var won atomic.Int64
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			if ok, err := s.CompareAndSwap(ctx, key, nil, []byte(strconv.Itoa(i)), long); err != nil {
				t.Error(err)
			} else if ok {
				won.Add(1)
			}
			if _, err := s.Increment(ctx, key+":n", 1, long); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Errorf("%d calls created the key, want 1", won.Load())
	}
	want(t, s, key+":n", "50")
	must(t, s.Forget(ctx, key))
	must(t, s.Forget(ctx, key+":n"))
}

func limiter(t *testing.T, s cache.Store, key string) {
	l, ok := s.(cache.Limiter)
	if !ok {
		t.Skip("the store is not a cache.Limiter")
	}
	ctx := t.Context()
	few, many := cache.Limit{Max: 3, Per: time.Hour}, cache.Limit{Max: 5, Per: 24 * time.Hour}
	// near checks a wait on a clock that moves while the test runs.
	near := func(what string, want time.Duration, limits ...cache.Limit) {
		t.Helper()
		wait, err := l.Take(ctx, key, limits)
		if err != nil || wait > want || wait < want-time.Minute || (want > 0 && wait <= 0) {
			t.Errorf("%s: Take = %s, %v, want about %s", what, wait, err, want)
		}
	}
	for range 3 {
		near("within both", 0, few, many)
	}
	for range 10 {
		near("over the first", 20*time.Minute, many, few)
	}
	near("the refused calls cost nothing", 0, many)
	near("the last of the second", 0, many)
	near("over both, the longest wait", 24*time.Hour/5, few, many)
	near("a larger limit keeps what was used", 0, cache.Limit{Max: 100, Per: 48 * time.Hour})
	must(t, s.Forget(ctx, key))
	near("forgotten", 0, few, many)
	must(t, s.Forget(ctx, key))

	// Calls come back one at a time.
	quick := cache.Limit{Max: 2, Per: 400 * time.Millisecond}
	near("quick", 0, quick)
	near("quick", 0, quick)
	if wait, err := l.Take(ctx, key, []cache.Limit{quick}); err != nil || wait <= 0 || wait > 200*time.Millisecond {
		t.Errorf("Take over a quick limit = %s, %v, want up to 200ms", wait, err)
	} else {
		time.Sleep(wait + time.Millisecond)
		near("after the wait", 0, quick)
	}
}

func limiterConcurrent(t *testing.T, s cache.Store, key string) {
	l, ok := s.(cache.Limiter)
	if !ok {
		t.Skip("the store is not a cache.Limiter")
	}
	var passed atomic.Int64
	var wg sync.WaitGroup
	for range 200 {
		wg.Go(func() {
			wait, err := l.Take(t.Context(), key, []cache.Limit{{Max: 70, Per: 24 * time.Hour}})
			if err != nil {
				t.Error(err)
			} else if wait == 0 {
				passed.Add(1)
			}
		})
	}
	wg.Wait()
	if passed.Load() != 70 {
		t.Errorf("%d calls passed, want exactly 70", passed.Load())
	}
	must(t, s.Forget(t.Context(), key))
}

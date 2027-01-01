package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Expired entries no one reads again must not pile up, whatever order they
// expire in.
func TestMemorySweep(t *testing.T) {
	now := time.Unix(0, 0)
	m := newMemory(clockOf(func() time.Time { return now }), DefaultMaxEntries)
	ctx := t.Context()
	for i := range 1000 {
		_ = m.Put(ctx, "old"+strconv.Itoa(i), nil, time.Duration(1+i*7919%1000)*time.Millisecond)
	}
	_ = m.Put(ctx, "keep", []byte("1"), Forever)
	now = now.Add(time.Second)
	for i := range 250 {
		_ = m.Put(ctx, "new", nil, time.Duration(i+1)*time.Minute)
	}
	if n := len(m.expiry[kept]) + len(m.expiry[puts]); len(m.entries) != 2 || n != 2 {
		t.Errorf("%d entries, %d in the heaps: want keep and new", len(m.entries), n)
	}
	if _, ok, _ := m.Get(ctx, "keep"); !ok {
		t.Error("the sweep dropped a live entry")
	}
}

// The heap and the map must agree after any mix of writes and removals.
func TestMemoryIndexes(t *testing.T) {
	now := time.Unix(0, 0)
	m := newMemory(clockOf(func() time.Time { return now }), DefaultMaxEntries)
	ctx := t.Context()
	for i := range 5000 {
		key := strconv.Itoa(i * 31 % 97)
		switch i % 6 {
		case 0:
			_ = m.Forget(ctx, key)
		case 1:
			_, _ = m.Increment(ctx, key, 1, time.Duration(i%13+1)*time.Second)
		case 2:
			_, _ = m.ForgetIf(ctx, key, []byte("1"))
		case 3:
			_, _ = m.CompareAndSwap(ctx, key, nil, []byte("1"), time.Duration(i%11+1)*time.Second)
		case 4:
			_, _ = m.TakeStatus(ctx, key, []Limit{{Max: i%3 + 1, Per: time.Duration(i%19+1) * time.Second}})
		default:
			_ = m.Put(ctx, key, []byte("1"), time.Duration(i%17+1)*time.Second)
		}
		now = now.Add(100 * time.Millisecond)
		checkIndexes(t, m)
		if t.Failed() {
			t.Fatalf("after step %d", i)
		}
	}
}

// checkIndexes fails the test unless the map and the heaps of m agree.
func checkIndexes(t *testing.T, m *memory) {
	t.Helper()
	if n := len(m.expiry[kept]) + len(m.expiry[puts]); len(m.entries) != n {
		t.Errorf("%d entries, %d in the heaps", len(m.entries), n)
	}
	for kind, h := range m.expiry {
		for j, e := range h {
			if e.kind != kind || e.index != j || m.entries[e.key] != e || (j > 0 && h.Less(j, (j-1)/2)) {
				t.Errorf("entry %q is misplaced at %d", e.key, j)
			}
		}
	}
}

func TestDeploy(t *testing.T) {
	redis := []Driver{{Name: "redis"}}
	for _, tc := range []struct {
		cfg  Config
		warn bool
	}{
		{Config{Driver: Memory}, true},
		{Config{Driver: Memory, URL: "redis://s3cret"}, true},
		{Config{Driver: Memory, Drivers: redis}, true},
		{Config{Driver: "redis", Drivers: redis, URL: "redis://s3cret"}, false},
		{Config{Driver: Memory, Drivers: redis, Store: newMemory(clockOf(time.Now), DefaultMaxEntries)}, false},
	} {
		got := deploy(tc.cfg)
		if (len(got) > 0) != tc.warn || strings.Contains(strings.Join(got, ""), "s3cret") {
			t.Errorf("deploy(%+v) = %q, want a warning: %v", tc.cfg, got, tc.warn)
		}
	}
}

func TestMemoryCompareAndSwap(t *testing.T) {
	now := time.Unix(0, 0)
	m := newMemory(clockOf(func() time.Time { return now }), DefaultMaxEntries)
	for i, step := range []struct {
		old, value string // an empty old means a missing key
		want       bool
	}{
		{"x", "a", false}, {"", "a", true}, {"", "b", false}, {"x", "b", false}, {"a", "b", true}, {"a", "c", false}, {"b", "c", true},
	} {
		var old []byte
		if step.old != "" {
			old = []byte(step.old)
		}
		if ok, err := m.CompareAndSwap(t.Context(), "k", old, []byte(step.value), time.Minute); ok != step.want || err != nil {
			t.Errorf("step %d: swap %q for %q = %v, %v, want %v", i, step.old, step.value, ok, err, step.want)
		}
	}
	now = now.Add(time.Minute)
	if ok, _ := m.CompareAndSwap(t.Context(), "k", []byte("c"), []byte("d"), time.Minute); ok {
		t.Error("an expired value was swapped")
	}
	if ok, _ := m.CompareAndSwap(t.Context(), "k", nil, []byte("d"), time.Minute); !ok {
		t.Error("an expired value still counts as present")
	}
}

func BenchmarkMemory(b *testing.B) {
	m := newMemory(clockOf(time.Now), DefaultMaxEntries)
	ctx := b.Context()
	keys := make([]string, 10_000)
	for i := range keys {
		keys[i] = fmt.Sprintf("key%d", i)
		_ = m.Put(ctx, keys[i], []byte("1"), time.Hour)
	}
	b.Run("Get", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; b.Loop(); i++ {
			_, _, _ = m.Get(ctx, keys[i%len(keys)])
		}
	})
	b.Run("Increment", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; b.Loop(); i++ {
			_, _ = m.Increment(ctx, keys[i%len(keys)], 1, time.Hour)
		}
	})
}

// A full store drops plain values to make room, never a count or a lock, and
// never holds more than its limit.
func TestMemoryLimit(t *testing.T) {
	now := time.Unix(0, 0)
	m := newMemory(clockOf(func() time.Time { return now }), 3)
	ctx := t.Context()
	_, _ = m.CompareAndSwap(ctx, "limit", nil, []byte("1"), time.Minute)
	_ = m.Put(ctx, "soon", []byte("1"), time.Minute)
	_ = m.Put(ctx, "late", []byte("1"), time.Hour)

	// The Put value that expires first goes, not the count that expires with it.
	if ok, err := m.CompareAndSwap(ctx, "lock", nil, []byte("1"), time.Hour); !ok || err != nil {
		t.Fatalf("CompareAndSwap on a full store with values = %v, %v", ok, err)
	}
	if _, ok, _ := m.Get(ctx, "soon"); ok {
		t.Error("the value that expires first was not dropped")
	}
	if _, err := m.Increment(ctx, "counter", 1, time.Hour); err != nil { // drops late
		t.Fatal(err)
	}

	for i := range 100 {
		key := "flood" + strconv.Itoa(i)
		if _, err := m.CompareAndSwap(ctx, key, nil, []byte("1"), time.Hour); !errors.Is(err, ErrFull) {
			t.Fatalf("CompareAndSwap = %v, want ErrFull", err)
		}
		if _, err := m.Increment(ctx, key, 1, time.Hour); !errors.Is(err, ErrFull) {
			t.Fatalf("Increment = %v, want ErrFull", err)
		}
		if err := m.Put(ctx, key, nil, time.Hour); !errors.Is(err, ErrFull) {
			t.Fatalf("Put = %v, want ErrFull", err)
		}
	}
	if len(m.entries) != 3 {
		t.Fatalf("%d entries, want 3", len(m.entries))
	}
	// Keys already there still change.
	if ok, err := m.CompareAndSwap(ctx, "limit", []byte("1"), []byte("2"), time.Minute); !ok || err != nil {
		t.Errorf("CompareAndSwap of a held key = %v, %v", ok, err)
	}
	// Expiry makes room again.
	now = now.Add(time.Minute)
	if ok, err := m.CompareAndSwap(ctx, "new", nil, []byte("1"), time.Hour); !ok || err != nil {
		t.Errorf("CompareAndSwap after an expiry = %v, %v", ok, err)
	}
}

// A counter that Put started is not dropped either.
func TestMemoryLimitKeepsIncrementedValues(t *testing.T) {
	m := newMemory(clockOf(time.Now), 1)
	ctx := t.Context()
	_ = m.Put(ctx, "n", []byte("1"), time.Hour)
	_, _ = m.Increment(ctx, "n", 1, time.Hour)
	if err := m.Put(ctx, "other", nil, time.Hour); !errors.Is(err, ErrFull) {
		t.Fatalf("Put = %v, want ErrFull", err)
	}
}

func TestValidate(t *testing.T) {
	opened := false
	open := func(string) (Store, error) { opened = true; return nil, nil }
	for _, tc := range []struct {
		cfg  Config
		want string
	}{
		{Config{Driver: Memory}, ""},
		{Config{Driver: Memory, MaxEntries: -1}, "CACHE_MAX_ENTRIES"},
		{Config{Driver: "redis"}, `_ "github.com/go-origo/origo/cache/redis"`},
		{Config{Driver: "redis", Drivers: []Driver{{Name: "redis", Open: open}}}, "CACHE_URL is not set"},
		{Config{Driver: "redis", Drivers: []Driver{{Name: "redis", Open: open}}, URL: "redis://x"}, ""},
		{Config{Driver: "bogus", Store: newMemory(clockOf(time.Now), 1)}, ""},
	} {
		err := validate(tc.cfg)
		if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("validate(%+v) = %v, want %q", tc.cfg, err, tc.want)
		}
	}
	if opened {
		t.Error("validate opened a driver")
	}
}

// storeOnly hides TakeStatus, so that Hit counts with Get and CompareAndSwap.
type storeOnly struct{ Store }

// The memory store must answer, store, drop and refuse exactly as Hit does on a store that
// is no Limiter, also when both count in one store.
func TestMemoryTakeStatusParity(t *testing.T) {
	now := time.Unix(1_800_000_000, 1)
	clock := clockOf(func() time.Time { return now })
	direct, generic, mixed := newMemory(clock, 4), newMemory(clock, 4), newMemory(clock, 4)
	stores := []*memory{direct, generic, mixed}
	sets := [][]Limit{
		{{1, time.Second}},
		{{3, time.Second}, {5, time.Minute}},
		{{5, time.Minute}, {2, time.Second}},
		{{10, time.Minute}, {4, time.Second}, {20, time.Hour}},
		{{7, time.Second}, {11, 2 * time.Second}, {13, 3 * time.Second}, {17, 5 * time.Second}, {19, 7 * time.Second}},
		{{1_000_000_000, time.Hour}},
	}
	rnd := rand.New(rand.NewPCG(1, 2))
	ctx := t.Context()
	const steps = 2_000
	for step := range steps {
		key := strconv.Itoa(rnd.IntN(6))
		switch n := rnd.IntN(20); {
		case n == 0:
			for _, m := range stores {
				_ = m.Forget(ctx, (&state{}).limitKey("x", key))
			}
		case n == 1:
			for _, m := range stores {
				_ = m.Put(ctx, "value"+key, []byte("1"), time.Second)
			}
		case n < 8:
			now = now.Add(time.Duration(rnd.Int64N(int64(500 * time.Millisecond))))
		case n == 8:
			now = now.Add(time.Duration(rnd.Int64N(int64(time.Minute))))
		default:
			limits := sets[rnd.IntN(len(sets))]
			count := func(s Store) (LimitStatus, error) {
				return (&state{store: s, now: clock}).count(ctx, "x", key, limits)
			}
			want, wantErr := count(storeOnly{generic})
			got, err := count(direct)
			either := Store(mixed)
			if rnd.IntN(2) == 0 {
				either = storeOnly{mixed}
			}
			both, bothErr := count(either)
			if got != want || both != want || !errors.Is(err, wantErr) || !errors.Is(bothErr, wantErr) {
				t.Fatalf("step %d: count(%s, %v) = %+v, %v, and %+v, %v in both ways, want %+v, %v", step, key, limits, got, err, both, bothErr, want, wantErr)
			}
		}
		if step%10 == 0 || step == steps-1 {
			for _, m := range []*memory{direct, mixed} {
				same := maps.EqualFunc(m.entries, generic.entries, func(a, b *entry) bool {
					return bytes.Equal(a.bytes(), b.bytes()) && a.expires.Equal(b.expires) && a.kind == b.kind
				})
				if !same {
					t.Fatalf("step %d: the stores hold %v and %v", step, slices.Sorted(maps.Keys(m.entries)), slices.Sorted(maps.Keys(generic.entries)))
				}
				checkIndexes(t, m)
			}
		}
	}
}

func TestMemoryTakeStatus(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	m := newMemory(clockOf(func() time.Time { return now }), DefaultMaxEntries)
	ctx := t.Context()
	minute, hour := Limit{Max: 2, Per: time.Minute}, Limit{Max: 10, Per: time.Hour}
	if _, err := m.TakeStatus(ctx, "k", []Limit{minute, hour}); err != nil {
		t.Fatal(err)
	}

	// The count is a value like any other to the methods of Store.
	before, ok, _ := m.Get(ctx, "k")
	if !ok || !bytes.Contains(before, []byte(`"per":`)) {
		t.Fatalf("Get = %q, %v, want the count as JSON", before, ok)
	}
	old := bytes.Clone(before)
	_, _ = m.TakeStatus(ctx, "k", []Limit{minute, hour})
	if !bytes.Equal(before, old) {
		t.Error("a call changed the bytes that Get returned")
	}
	if done, _ := m.CompareAndSwap(ctx, "k", old, []byte("1"), time.Hour); done {
		t.Error("CompareAndSwap took an old count for the current one")
	}
	if _, err := m.Increment(ctx, "k", 1, time.Hour); !errors.Is(err, ErrNotInteger) {
		t.Errorf("Increment of a count = %v, want ErrNotInteger", err)
	}
	if _ = m.Put(ctx, "k", []byte(`"x"`), time.Hour); m.entries["k"].buckets != nil {
		t.Error("Put kept the count")
	}
	if _, err := m.TakeStatus(ctx, "k", []Limit{minute}); err == nil {
		t.Error("TakeStatus counted in a value that is no count")
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := m.TakeStatus(canceled, "new", []Limit{minute}); !errors.Is(err, context.Canceled) || m.entries["new"] != nil {
		t.Errorf("TakeStatus with a canceled ctx = %v, want context.Canceled and no count", err)
	}
}

// Calls for an existing key change its count in place.
func TestMemoryTakeStatusAllocations(t *testing.T) {
	m := newMemory(clockOf(time.Now), DefaultMaxEntries)
	ctx := t.Context()
	limits := []Limit{{Max: 1_000_000, Per: time.Hour}, {Max: 10_000_000, Per: 24 * time.Hour}}
	_, _ = m.TakeStatus(ctx, "k", limits)
	if n := testing.AllocsPerRun(1000, func() { _, _ = m.TakeStatus(ctx, "k", limits) }); n != 0 {
		t.Errorf("%v allocations for each call, want none", n)
	}
}

func TestMemoryTakeStatusConcurrent(t *testing.T) {
	m := newMemory(clockOf(time.Now), 64)
	ctx := t.Context()
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Go(func() {
			for i := range 25 {
				// Keys that come and go, and expire between two calls.
				key := strconv.Itoa((g + i) % 96)
				_, _ = m.TakeStatus(ctx, key, []Limit{{Max: 1_000_000_000, Per: time.Hour}})
				_, _, _ = m.Get(ctx, key)
				_ = m.Put(ctx, key, []byte("1"), time.Duration(i+1)*time.Microsecond)
				_ = m.Forget(ctx, strconv.Itoa(i))
			}
		})
	}
	wg.Wait()
	checkIndexes(t, m)
}

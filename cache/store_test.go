package cache

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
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
		switch i % 5 {
		case 0:
			_ = m.Forget(ctx, key)
		case 1:
			_, _ = m.Increment(ctx, key, 1, time.Duration(i%13+1)*time.Second)
		case 2:
			_, _ = m.ForgetIf(ctx, key, []byte("1"))
		case 3:
			_, _ = m.CompareAndSwap(ctx, key, nil, []byte("1"), time.Duration(i%11+1)*time.Second)
		default:
			_ = m.Put(ctx, key, []byte("1"), time.Duration(i%17+1)*time.Second)
		}
		now = now.Add(100 * time.Millisecond)
		if n := len(m.expiry[kept]) + len(m.expiry[puts]); len(m.entries) != n {
			t.Fatalf("step %d: %d entries, %d in the heaps", i, len(m.entries), n)
		}
		for kind, h := range m.expiry {
			for j, e := range h {
				if e.kind != kind || e.index != j || m.entries[e.key] != e || (j > 0 && h.Less(j, (j-1)/2)) {
					t.Fatalf("step %d: entry %q is misplaced at %d", i, e.key, j)
				}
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

package cache

import (
	"fmt"
	"strconv"
	"testing"
	"time"
)

// Expired entries no one reads again must not pile up, whatever order they
// expire in.
func TestMemorySweep(t *testing.T) {
	now := time.Unix(0, 0)
	m := newMemory(func() time.Time { return now })
	ctx := t.Context()
	for i := range 1000 {
		_ = m.Put(ctx, "old"+strconv.Itoa(i), nil, time.Duration(1+i*7919%1000)*time.Millisecond)
	}
	_ = m.Put(ctx, "keep", []byte("1"), Forever)
	now = now.Add(time.Second)
	for i := range 250 {
		_ = m.Put(ctx, "new", nil, time.Duration(i+1)*time.Minute)
	}
	if len(m.entries) != 2 || len(m.expiry) != 2 {
		t.Errorf("%d entries, %d in the heap: want keep and new", len(m.entries), len(m.expiry))
	}
	if _, ok, _ := m.Get(ctx, "keep"); !ok {
		t.Error("the sweep dropped a live entry")
	}
}

// The heap and the map must agree after any mix of writes and removals.
func TestMemoryIndexes(t *testing.T) {
	now := time.Unix(0, 0)
	m := newMemory(func() time.Time { return now })
	ctx := t.Context()
	for i := range 5000 {
		key := strconv.Itoa(i * 31 % 97)
		switch i % 5 {
		case 0:
			_ = m.Forget(ctx, key)
		case 1:
			_, _, _ = m.Increment(ctx, key, 1, time.Duration(i%13+1)*time.Second)
		case 2:
			_, _ = m.ForgetIf(ctx, key, []byte("1"))
		default:
			_ = m.Put(ctx, key, []byte("1"), time.Duration(i%17+1)*time.Second)
		}
		now = now.Add(100 * time.Millisecond)
		if len(m.entries) != len(m.expiry) {
			t.Fatalf("step %d: %d entries, %d in the heap", i, len(m.entries), len(m.expiry))
		}
		for j, e := range m.expiry {
			if e.index != j || m.entries[e.key] != e || (j > 0 && m.expiry.Less(j, (j-1)/2)) {
				t.Fatalf("step %d: entry %q is misplaced at %d", i, e.key, j)
			}
		}
	}
}

func BenchmarkMemory(b *testing.B) {
	m := newMemory(time.Now)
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
			_, _, _ = m.Increment(ctx, keys[i%len(keys)], 1, time.Hour)
		}
	})
}

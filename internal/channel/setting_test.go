package channel

import (
	"strings"
	"testing"
	"time"
)

type values map[any]any

func (v values) Value(key any) (any, bool) {
	x, ok := v[key]
	return x, ok
}

type testKey struct{}

func TestSetting(t *testing.T) {
	if _, ok, err := Setting[int64](values{}, testKey{}, "x"); ok || err != nil {
		t.Fatalf("unset: ok=%v err=%v", ok, err)
	}
	if v, ok, err := Setting[int64](values{testKey{}: 10 << 20}, testKey{}, "x"); !ok || err != nil || v != 10<<20 {
		t.Fatalf("int to int64: %v %v %v", v, ok, err)
	}
	if v, ok, err := Setting[uint32](values{testKey{}: 7}, testKey{}, "x"); !ok || err != nil || v != 7 {
		t.Fatalf("int to uint32: %v %v %v", v, ok, err)
	}
	if v, ok, err := Setting[time.Duration](values{testKey{}: time.Second}, testKey{}, "x"); !ok || err != nil || v != time.Second {
		t.Fatalf("duration: %v %v %v", v, ok, err)
	}
	if v, ok, err := Setting[bool](values{testKey{}: true}, testKey{}, "x"); !ok || err != nil || !v {
		t.Fatalf("bool: %v %v %v", v, ok, err)
	}
	for _, tc := range []struct {
		value any
		want  string
	}{
		{30, "x requires a time.Duration value, got int"},
		{"1s", "x requires a time.Duration value, got string"},
		{nil, "x requires a time.Duration value, got <nil>"},
	} {
		if _, ok, err := Setting[time.Duration](values{testKey{}: tc.value}, testKey{}, "x"); ok || err == nil || err.Error() != tc.want {
			t.Errorf("%#v: ok=%v err=%v", tc.value, ok, err)
		}
	}
	if _, _, err := Setting[string](values{testKey{}: 42}, testKey{}, "x"); err == nil || err.Error() != "x requires a string value, got int" {
		t.Errorf("int for string: %v", err)
	}
	if _, _, err := Setting[uint8](values{testKey{}: 300}, testKey{}, "x"); err == nil || !strings.Contains(err.Error(), "does not fit") {
		t.Errorf("overflow: %v", err)
	}
	if _, _, err := Setting[uint](values{testKey{}: -1}, testKey{}, "x"); err == nil {
		t.Error("negative to uint passed")
	}
}

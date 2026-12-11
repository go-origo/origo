package channel

import (
	"fmt"
	"reflect"
	"time"
)

// Valuer is the part of *core.Info that reads chain metadata set with Set.
type Valuer interface {
	Value(key any) (any, bool)
}

// Setting reads the value a chain set for key, reporting whether one was set.
// A value of another type is an error naming the setting, so channels can fail
// at Attach instead of ignoring it. An int is accepted for any other integer
// T, because untyped constants such as 10<<20 arrive as int; time.Duration is
// excluded so a bare 30 is never read as 30ns.
func Setting[T any](info Valuer, key any, name string) (T, bool, error) {
	var zero T
	raw, ok := info.Value(key)
	if !ok {
		return zero, false, nil
	}
	if v, ok := raw.(T); ok {
		return v, true, nil
	}
	want := reflect.TypeFor[T]()
	if n, ok := raw.(int); ok && want != reflect.TypeFor[time.Duration]() {
		v := reflect.New(want).Elem()
		switch want.Kind() {
		case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			if v.OverflowInt(int64(n)) {
				return zero, false, fmt.Errorf("%s: %d does not fit in %v", name, n, want)
			}
			v.SetInt(int64(n))
			return v.Interface().(T), true, nil
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			if n < 0 || v.OverflowUint(uint64(n)) {
				return zero, false, fmt.Errorf("%s: %d does not fit in %v", name, n, want)
			}
			v.SetUint(uint64(n))
			return v.Interface().(T), true, nil
		}
	}
	return zero, false, fmt.Errorf("%s requires a %v value, got %T", name, want, raw)
}

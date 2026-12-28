package feature

import (
	"bytes"
	"fmt"

	"github.com/go-origo/origo/internal/channel"
)

// inactive is how the store keeps an inactive answer of any type.
var inactive = []byte("false")

func encode[V any](name string, value V) ([]byte, error) {
	if isZero(value) {
		return inactive, nil
	}
	raw, err := channel.MarshalJSON(value)
	if err != nil {
		return nil, fmt.Errorf("feature: encode the answer of %s: %w", name, err)
	}
	if bytes.Equal(raw, inactive) {
		return nil, fmt.Errorf("feature: an answer of %s encodes as false, which means inactive", name)
	}
	return raw, nil
}

// decode returns the stored answer, or false when it does not fit V. A bool is on for
// anything but false, so a feature that had variants stays on when it becomes a bool.
func decode[V any](raw []byte) (V, bool) {
	var value V
	if bytes.Equal(raw, inactive) {
		return value, true
	}
	if on, ok := any(&value).(*bool); ok {
		*on = true
		return value, true
	}
	return value, channel.UnmarshalJSON(raw, &value) == nil
}

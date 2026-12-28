// Package attr turns the arguments of tracing.Start and tracingtest.AssertSpan into
// OpenTelemetry attributes.
package attr

import (
	"fmt"
	"log/slog"

	"go.opentelemetry.io/otel/attribute"
)

// Of reads args as log/slog does: keys with their values, slog.Attr, and also
// OpenTelemetry's own attribute.KeyValue. A value without a key is under "!BADKEY".
func Of(args ...any) []attribute.KeyValue {
	attrs := make([]attribute.KeyValue, 0, len(args))
	for len(args) > 0 {
		first := args[0]
		args = args[1:]
		switch a := first.(type) {
		case attribute.KeyValue:
			attrs = append(attrs, a)
		case slog.Attr:
			attrs = append(attrs, of(a.Key, a.Value))
		case string:
			if len(args) == 0 {
				attrs = append(attrs, attribute.String("!BADKEY", a))
				break
			}
			attrs = append(attrs, of(a, slog.AnyValue(args[0])))
			args = args[1:]
		default:
			attrs = append(attrs, attribute.String("!BADKEY", fmt.Sprint(a)))
		}
	}
	return attrs
}

func of(key string, v slog.Value) attribute.KeyValue {
	v = v.Resolve()
	switch v.Kind() {
	case slog.KindBool:
		return attribute.Bool(key, v.Bool())
	case slog.KindInt64:
		return attribute.Int64(key, v.Int64())
	case slog.KindUint64:
		return attribute.Int64(key, int64(v.Uint64())) //nolint:gosec // OpenTelemetry has no unsigned attribute
	case slog.KindFloat64:
		return attribute.Float64(key, v.Float64())
	}
	switch s := v.Any().(type) {
	case []string:
		return attribute.StringSlice(key, s)
	case []int:
		return attribute.IntSlice(key, s)
	case []int64:
		return attribute.Int64Slice(key, s)
	case []float64:
		return attribute.Float64Slice(key, s)
	case []bool:
		return attribute.BoolSlice(key, s)
	}
	return attribute.String(key, v.String())
}

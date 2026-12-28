package log

import (
	"context"
	"log/slog"
	"slices"

	"github.com/go-origo/origo/internal/channel"
)

type contextKey struct{}

// values is what a context carries. It is never changed: each function below
// makes a new one.
type values struct {
	attrs  []slog.Attr
	hidden []hiddenValue
}

type hiddenValue struct {
	key   string
	value any
}

func from(ctx context.Context) values {
	v, _ := ctx.Value(contextKey{}).(values)
	return v
}

// With returns a copy of ctx whose log lines all carry the given attributes:
// alternating keys and values, or [slog.Attr] values, as in [slog.Logger.With].
//
//	ctx = log.With(ctx, "tenant", tenant.ID, "plan", tenant.Plan)
//
// A new value replaces the one ctx already has for its key. What the line itself
// has wins over an attribute of the same key here, so time, level, msg and
// message never show one.
//
// The lines that origo writes outside the middleware that called With, such as
// "command failed" and the one of the request, do not have the attributes. Their
// request_id leads to those that do.
func With(ctx context.Context, args ...any) context.Context {
	v := from(ctx)
	v.attrs = set(slices.Clone(v.attrs), slog.Group("", args...))
	return context.WithValue(ctx, contextKey{}, v)
}

// set adds a to attrs, or what is in it when it is a group without a key.
func set(attrs []slog.Attr, a slog.Attr) []slog.Attr {
	if group, ok := inline(a); ok {
		for _, m := range group {
			attrs = set(attrs, m)
		}
		return attrs
	}
	if i := indexAttr(attrs, a.Key); i >= 0 {
		attrs[i] = a
		return attrs
	}
	return append(attrs, a)
}

// Without returns a copy of ctx whose log lines no longer carry the attributes
// that [With] added under keys.
func Without(ctx context.Context, keys ...string) context.Context {
	v := from(ctx)
	v.attrs = slices.DeleteFunc(slices.Clone(v.attrs), func(a slog.Attr) bool { return slices.Contains(keys, a.Key) })
	return context.WithValue(ctx, contextKey{}, v)
}

// Value returns the value that [With] stored in ctx under key, and whether
// there is one.
func Value(ctx context.Context, key string) (slog.Value, bool) {
	attrs := from(ctx).attrs
	if i := indexAttr(attrs, key); i >= 0 {
		return attrs[i].Value, true
	}
	return slog.Value{}, false
}

// Attrs returns the attributes that [With] stored in ctx, in the order they were
// added, for example to send them to an error tracker. It leaves out hidden values.
func Attrs(ctx context.Context) []slog.Attr { return slices.Clone(from(ctx).attrs) }

// WithHidden returns a copy of ctx that carries value under key without writing
// it to the log. Read it with [Hidden].
func WithHidden(ctx context.Context, key string, value any) context.Context {
	v := from(ctx)
	v.hidden = append(withoutHidden(v.hidden, key), hiddenValue{key, value})
	return context.WithValue(ctx, contextKey{}, v)
}

// Hidden returns the value that [WithHidden] stored in ctx under key as a T, and
// whether there is one:
//
//	admin, ok := log.Hidden[int64](ctx, "impersonator")
//
// A value of another type is converted through JSON, so an int also reads as an
// int64. One that does not convert counts as missing.
func Hidden[T any](ctx context.Context, key string) (T, bool) {
	var out T
	hidden := from(ctx).hidden
	i := slices.IndexFunc(hidden, func(h hiddenValue) bool { return h.key == key })
	if i < 0 {
		return out, false
	}
	if v, ok := hidden[i].value.(T); ok {
		return v, true
	}
	b, err := channel.MarshalJSON(hidden[i].value)
	if err != nil {
		return out, false
	}
	if err := channel.UnmarshalJSON(b, &out); err != nil {
		return *new(T), false
	}
	return out, true
}

// WithoutHidden returns a copy of ctx without the hidden values under keys.
func WithoutHidden(ctx context.Context, keys ...string) context.Context {
	v := from(ctx)
	v.hidden = withoutHidden(v.hidden, keys...)
	return context.WithValue(ctx, contextKey{}, v)
}

func withoutHidden(hidden []hiddenValue, keys ...string) []hiddenValue {
	return slices.DeleteFunc(slices.Clone(hidden), func(h hiddenValue) bool { return slices.Contains(keys, h.key) })
}

func indexAttr(attrs []slog.Attr, key string) int {
	return slices.IndexFunc(attrs, func(a slog.Attr) bool { return a.Key == key })
}

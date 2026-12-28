package channel

// Valuer is the part of *core.Info that reads chain metadata.
type Valuer interface {
	Value(key any) (any, bool)
}

// Setting reads the value a channel option stored under key, reporting whether
// one was set. Keys are unexported and options typed, so the value is always a T.
func Setting[T any](info Valuer, key any) (T, bool) {
	v, ok := info.Value(key)
	t, _ := v.(T)
	return t, ok
}

// UndocumentedKey is the setting of web.Undocumented, which the manifest reads too.
type UndocumentedKey struct{}

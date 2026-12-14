package core

import "context"

// AppValue returns the value the app stored under key, when ctx belongs to an
// invocation of that app: a command, its middleware, or a nested Call. origo
// stores the state of its modules there, so a module such as origo/hash reads it
// from ctx instead of a global. Outside an invocation it reports false.
func AppValue(ctx context.Context, key any) (any, bool) {
	if ctx == nil {
		return nil, false
	}
	rc, _ := ctx.Value(runCtxKey{}).(*runCtx)
	if rc == nil || rc.running == nil || rc.running.Command == nil {
		return nil, false
	}
	v, ok := rc.running.Command.s.values[key]
	return v, ok
}

// AppValue returns the value the app stored under key, as AppValue does for an
// invocation ctx. Extensions read it in Setup, for example to check at build time
// that a module they rely on is configured, instead of failing at the first call.
func (e *Ext[S]) AppValue(key any) (any, bool) {
	if e == nil || e.n == nil || e.n.shared == nil {
		return nil, false
	}
	v, ok := e.n.values[key]
	return v, ok
}

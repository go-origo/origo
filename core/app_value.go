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

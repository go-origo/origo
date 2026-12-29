package core

import (
	"context"

	"github.com/go-origo/origo/internal/channel"
)

// appCtxKey holds the *shared of the app whose HTTP server handles a request.
type appCtxKey struct{}

// requestContext starts a new HTTP request without inheriting the caller's
// invocation or response headers. Keep cancellation and user values.
type requestContext struct{ context.Context }

func (c requestContext) Value(key any) any {
	switch key.(type) {
	case runCtxKey, currentKey, givenKey, responseHeaderSinkKey, responseHeaderKey,
		channel.BrowserSessionKey, channel.CallContextKey,
		channel.ConnectionSessionKey, channel.MCPMatchKey, channel.RemoteAddrKey:
		return nil
	}
	return c.Context.Value(key)
}

// AppContext returns ctx carrying the app, so that AppValue and Now work in code
// the web channel runs around commands: middleware and mounted handlers. It
// returns ctx itself when ctx already carries the app.
func (b *Built) AppContext(_ channel.Key, ctx context.Context) context.Context {
	s, _ := ctx.Value(appCtxKey{}).(*shared)
	if rc, _ := ctx.Value(runCtxKey{}).(*runCtx); rc != nil || s != nil && s != b.s {
		ctx = requestContext{ctx}
	}
	if s == b.s {
		return ctx
	}
	return context.WithValue(ctx, appCtxKey{}, b.s)
}

// AppValue returns the value the app stored under key, when ctx belongs to an
// invocation of that app (a command, its middleware, or a nested Call) or to a
// request its HTTP server handles, as in web.Config.Middleware. origo stores the
// state of its modules there, so a module such as origo/hash reads it from ctx
// instead of a global. Elsewhere it reports false.
func AppValue(ctx context.Context, key any) (any, bool) {
	s := appOf(ctx)
	if s == nil {
		return nil, false
	}
	v, ok := s.values[key]
	return v, ok
}

// appOf returns the app that ctx belongs to, as AppValue says, or nil.
func appOf(ctx context.Context) *shared {
	if ctx == nil {
		return nil
	}
	rc, _ := ctx.Value(runCtxKey{}).(*runCtx)
	if rc == nil {
		s, _ := ctx.Value(appCtxKey{}).(*shared)
		return s
	}
	if rc.running == nil || rc.running.Command == nil {
		return nil
	}
	return rc.running.Command.s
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

// AppContext returns ctx carrying the app, for a first-party module whose Setup checks
// another one that finds its state in ctx, such as origo/hash.
func (e *Ext[S]) AppContext(_ channel.Key, ctx context.Context) context.Context {
	return context.WithValue(ctx, appCtxKey{}, e.n.shared)
}

// Built returns what a channel gets of the app, for a first-party module without a channel.
// Its commands are not listed.
func (e *Ext[S]) Built(_ channel.Key) *Built { return &Built{s: e.n.shared} }

// HasChannel reports whether origo.Config has the named channel, for a first-party module
// whose Setup binds a command only then.
func (e *Ext[S]) HasChannel(_ channel.Key, name string) bool {
	return e != nil && e.n != nil && e.n.channelNames[name] != nil
}

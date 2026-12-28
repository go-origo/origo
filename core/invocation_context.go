package core

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/go-origo/origo/internal/channel"
)

type runCtxKey struct{}

type headerState struct {
	sink      channel.ResponseHeaderSink
	headerFn  func(string, string, bool)
	capture   bool
	disabled  bool
	hideGiven bool
	mu        sync.Mutex
	closed    bool
	hdrs      []channel.ResponseHeader
}

var (
	headersDisabled        = headerState{disabled: true}
	headersDisabledNoGiven = headerState{disabled: true, hideGiven: true}
	headersClosed          = headerState{disabled: true}
)

type runCtx struct {
	context.Context
	running    *Running
	hdrs       atomic.Pointer[headerState]
	remoteAddr string
	// reported lists the errors passed to Report. Only the outermost invocation has any.
	reported atomic.Pointer[reportedError]
	memory   atomic.Pointer[sync.Map] // of CallMemory
}

// CallMemory returns what the call ctx belongs to keeps under key until it ends, and
// keeps what create returns when there is nothing yet. A nested Call, its middleware and
// its listeners share the memory of their caller; a call from a channel starts empty,
// also inside another one, as a job does inside queue:work. It returns nil when ctx does
// not belong to a call.
func CallMemory(_ channel.Key, ctx context.Context, key any, create func() any) any {
	if ctx == nil {
		return nil
	}
	rc, _ := ctx.Value(runCtxKey{}).(*runCtx)
	if rc == nil {
		return nil
	}
	for rc.running.Channel == "" {
		caller, _ := rc.Context.Value(runCtxKey{}).(*runCtx)
		if caller == nil {
			break
		}
		rc = caller
	}
	memory := rc.memory.Load()
	if memory == nil {
		rc.memory.CompareAndSwap(nil, new(sync.Map))
		memory = rc.memory.Load()
	}
	if v, ok := memory.Load(key); ok {
		return v
	}
	v, _ := memory.LoadOrStore(key, create())
	return v
}

func (r *runCtx) writeHeader(name, value string, add bool) {
	st := r.hdrs.Load()
	if st != nil && st.disabled {
		return
	}
	if st == nil {
		newSt := &headerState{capture: true}
		if r.hdrs.CompareAndSwap(nil, newSt) {
			st = newSt
		} else {
			st = r.hdrs.Load()
			if st.disabled {
				return
			}
		}
	}
	if !st.capture {
		if st.sink != nil {
			st.sink.WriteResponseHeader(name, value, add)
		} else if st.headerFn != nil {
			st.headerFn(name, value, add)
		}
		return
	}
	st.mu.Lock()
	if !st.closed {
		st.hdrs = append(st.hdrs, channel.ResponseHeader{Name: name, Value: value, Add: add})
	}
	st.mu.Unlock()
}

func (r *runCtx) closeAndTakeHeaders() []channel.ResponseHeader {
	if r.hdrs.CompareAndSwap(nil, &headersClosed) {
		return nil
	}
	st := r.hdrs.Load()
	if st == nil || st.disabled || !st.capture {
		return nil
	}
	st.mu.Lock()
	st.closed = true
	out := st.hdrs
	st.hdrs = nil
	st.mu.Unlock()
	return out
}

func (r *runCtx) Value(key any) any {
	switch key.(type) {
	case runCtxKey:
		return r
	case givenKey:
		if r.running.Channel != "" {
			return nil
		}
		if st := r.hdrs.Load(); st != nil && st.hideGiven {
			return nil
		}
	case channel.RemoteAddrKey:
		if r.remoteAddr != "" {
			return r.remoteAddr
		}
	case currentKey:
		return *r.running
	case responseHeaderSinkKey:
		if st := r.hdrs.Load(); st != nil && !st.disabled && st.sink != nil {
			return st.sink
		}
		return nil
	case responseHeaderKey:
		if st := r.hdrs.Load(); st != nil && !st.disabled && st.headerFn != nil {
			return st.headerFn
		}
		return nil
	}
	return r.Context.Value(key)
}

func withRunContextNoGiven(ctx context.Context, c *Info, v *View) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	var running *Running
	if v != nil {
		running = &v.running
	} else {
		running = &Running{"", c}
	}
	rc := &runCtx{
		Context: ctx,
		running: running,
	}
	rc.hdrs.Store(&headersDisabledNoGiven)
	return rc
}

//nolint:contextcheck // defensive fallback to context.Background when a caller passes nil
func withRunContextCapture(ctx context.Context, c *Info, ch string, req channel.Request, v *View, capture bool) *runCtx {
	if ctx == nil {
		ctx = context.Background()
	}
	var running *Running
	if v != nil {
		running = &v.running
	} else {
		running = &Running{ch, c}
	}
	rc := &runCtx{
		Context:    ctx,
		running:    running,
		remoteAddr: req.RemoteAddr,
	}
	if !capture {
		if req.ResponseHeaderSink != nil || req.ResponseHeader != nil {
			rc.hdrs.Store(&headerState{sink: req.ResponseHeaderSink, headerFn: req.ResponseHeader})
		} else {
			rc.hdrs.Store(&headersDisabled)
		}
	}
	return rc
}

func withRunContext(ctx context.Context, c *Info, ch string, req channel.Request, v *View) context.Context {
	return withRunContextCapture(ctx, c, ch, req, v, false)
}

type currentKey struct{}

// Running identifies the command and channel associated with a context.
type Running struct {
	Channel string
	Command *Info
}

// Current returns the invocation associated with ctx, if any.
func Current(ctx context.Context) Running {
	if ctx == nil {
		return Running{}
	}
	if rc, ok := ctx.(*runCtx); ok {
		return *rc.running
	}
	if rc, ok := ctx.Value(runCtxKey{}).(*runCtx); ok && rc != nil {
		return *rc.running
	}
	c, _ := ctx.Value(currentKey{}).(Running)
	return c
}

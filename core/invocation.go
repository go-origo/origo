package core

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/go-origo/origo/internal/channel"
)

func runTyped[O any](ctx context.Context, c *Info, callPool *atomic.Pointer[sync.Pool], src source, v *View, execute func(context.Context, source, *call) (O, error)) (out O, err error) {
	return runInvocation(withRunContext(ctx, c, src.channel, src.req, v), c, callPool, src, v, execute)
}

// runInvocation is runTyped with the context of the invocation already made.
func runInvocation[O any](ctx context.Context, c *Info, callPool *atomic.Pointer[sync.Pool], src source, v *View, execute func(context.Context, source, *call) (O, error)) (out O, err error) {
	if c.s.observers != nil {
		var end func(error, ...slog.Attr)
		ctx, end = c.observe(ctx, src.channel)
		defer endOp(end, &err)
	}
	src.origin = c
	if len(v.mws) == 0 && len(v.ext) == 0 && len(v.befores) == 0 {
		defer recoverCall(&err)
		out, err = execute(ctx, src, nil)
		if err != nil {
			var zero O
			return zero, err
		}
		return out, nil
	}
	return runPipelineTyped(ctx, callPool, src, v, execute)
}

type callRunner interface {
	run(context.Context) error
}

type typedCall[O any] struct {
	call
	out         O
	exec        func(context.Context, source, *call) (O, error)
	inlineSlots [2]resolverSlot
}

func (tc *typedCall[O]) run(ctx context.Context) error {
	var err error
	tc.out, err = tc.exec(ctx, tc.src, &tc.call)
	return err
}

func getTypedCall[O any](ap *atomic.Pointer[sync.Pool]) (*sync.Pool, *typedCall[O]) {
	p := ap.Load()
	if p == nil {
		fresh := &sync.Pool{}
		if ap.CompareAndSwap(nil, fresh) {
			p = fresh
		} else {
			p = ap.Load()
		}
	}
	if raw := p.Get(); raw != nil {
		return p, raw.(*typedCall[O])
	}
	return p, new(typedCall[O])
}

var (
	anyCallPool atomic.Pointer[sync.Pool]
	rawCallPool atomic.Pointer[sync.Pool]
)

func runPipelineTyped[O any](ctx context.Context, callPool *atomic.Pointer[sync.Pool], src source, v *View, execute func(context.Context, source, *call) (O, error)) (out O, err error) {
	nFrames := len(v.mws)
	nSlots := len(v.ext)
	var (
		pool *sync.Pool
		tc   *typedCall[O]
	)
	if callPool != nil {
		pool, tc = getTypedCall[O](callPool)
	} else {
		tc = new(typedCall[O])
	}
	// stepFrames stays unpooled because a buggy middleware may retain next()/ctx
	// past return; call and resolverSlots are pooled safely once stepFrames close.
	if nFrames > 0 {
		tc.stepFrames = make([]stepFrame, nFrames)
	}
	if nSlots > 0 {
		if nSlots <= len(tc.inlineSlots) {
			tc.slots = tc.inlineSlots[:nSlots]
		} else {
			tc.slots = make([]resolverSlot, nSlots)
		}
	}
	tc.src = src
	tc.view = v
	tc.exec = execute
	tc.runner = tc
	err = tc.step(ctx, 0, nil)
	completed := tc.cmdCompleted
	out = tc.out
	if pool != nil {
		for i := range min(nSlots, len(tc.inlineSlots)) {
			tc.inlineSlots[i].val = resolvedValue{}
			tc.inlineSlots[i].done.Store(false)
		}
		tc.src = source{}
		tc.view = nil
		tc.stepFrames = nil
		tc.slots = nil
		tc.runner = nil
		tc.exec = nil
		var zeroO O
		tc.out = zeroO
		tc.confirmErr = nil
		tc.confirmDone = false
		tc.cmdCompleted = false
		pool.Put(tc)
	}
	if err != nil {
		var zero O
		return zero, err
	}
	if !completed {
		var zero O
		return zero, errors.New("origo: middleware returned success without completing the command")
	}
	return out, nil
}

func runAnyWith(rc *runCtx, src source, v *View, execAny func(context.Context, source, *call) (any, error)) (out any, err error) {
	var ctx context.Context = rc
	if c := rc.running.Command; c.s.observers != nil {
		var end func(error, ...slog.Attr)
		ctx, end = c.observe(ctx, src.channel)
		defer endOp(end, &err)
	}
	if len(v.mws) == 0 && len(v.ext) == 0 && len(v.befores) == 0 {
		defer recoverCall(&err)
		out, err = execAny(ctx, src, nil)
		if err != nil {
			return nil, err
		}
		return out, nil
	}
	return runPipelineTyped(ctx, &anyCallPool, src, v, execAny)
}

func recoverCall(err *error) {
	if p := recover(); p != nil {
		if perr, ok := p.(error); ok && errors.Is(perr, http.ErrAbortHandler) {
			panic(p)
		}
		*err = newPanicError(p)
	}
}

// RunRaw invokes the command's middleware and resolver pipeline for ch before running fn.
func (c *Info) RunRaw(_ channel.Key, ctx context.Context, ch string, req channel.Request, fn func(context.Context)) error {
	if c == nil || !c.s.done.Load() || c.s.buildErr != nil || c.rawHTTP == nil {
		return Internal
	}
	v, ok := c.viewPtr(ch)
	if !ok || ch == "" {
		return Internal
	}
	rc := withRunContext(ctx, c, ch, req, v)
	src := source{channel: ch, req: req}
	_, err := runInvocation(rc, c, &rawCallPool, src, v, func(ctx context.Context, _ source, _ *call) (struct{}, error) {
		if fn != nil {
			fn(ctx)
		}
		return struct{}{}, nil
	})
	if err != nil {
		return c.public(rc, v, err, req.OnRawError, req.OnError)
	}
	return nil
}

// Run invokes a command through one of its channels and translates its error.
func (c *Info) Run(_ channel.Key, ctx context.Context, ch string, req channel.Request) (any, error) {
	if c == nil || !c.s.done.Load() || c.s.buildErr != nil || c.rawHTTP != nil || c.Stream {
		return nil, Internal
	}
	v, ok := c.viewPtr(ch)
	if !ok || ch == "" {
		return nil, Internal
	}
	rc := withRunContextCapture(ctx, c, ch, req, v, false)
	src := source{origin: c, channel: ch, req: req, directBody: v.directBodyOK}
	out, err := c.runAny(rc, src, v)
	if err != nil {
		return nil, c.public(rc, v, err, req.OnRawError, req.OnError) //nolint:contextcheck // rc wraps caller ctx
	}
	return out, nil
}

// RunWithHeaders invokes a command through ch, capturing SetResponseHeader/AddResponseHeader
// calls inside runCtx without an extra sink allocation or fast-path mutex.
func (c *Info) RunWithHeaders(_ channel.Key, ctx context.Context, ch string, req channel.Request) (any, []channel.ResponseHeader, error) {
	if c == nil || !c.s.done.Load() || c.s.buildErr != nil || c.rawHTTP != nil || c.Stream {
		return nil, nil, Internal
	}
	v, ok := c.viewPtr(ch)
	if !ok || ch == "" {
		return nil, nil, Internal
	}
	rc := withRunContextCapture(ctx, c, ch, req, v, true)
	src := source{origin: c, channel: ch, req: req, directBody: v.directBodyOK}
	execFn := c.execAny
	if c.output != nil && c.output.canPtr && c.execAnyPtr != nil {
		execFn = c.execAnyPtr
	}
	out, err := runAnyWith(rc, src, v, execFn) //nolint:contextcheck // rc wraps caller ctx
	hdrs := rc.closeAndTakeHeaders()
	if err != nil {
		return nil, hdrs, c.public(rc, v, err, req.OnRawError, req.OnError) //nolint:contextcheck // rc wraps caller ctx
	}
	return out, hdrs, nil
}

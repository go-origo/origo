package core

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
)

type resolvedKind uint8

const (
	resolvedReflect resolvedKind = iota
	resolvedString
	resolvedInt
	resolvedUint
	resolvedBool
)

type resolvedValue struct {
	kind resolvedKind
	b    bool
	i64  int64
	u64  uint64
	str  string
	rv   reflect.Value
}

type resolverSlot struct {
	mu   sync.Mutex
	done atomic.Bool
	val  resolvedValue
}

type call struct {
	src          source
	view         *View
	stepFrames   []stepFrame
	slots        []resolverSlot
	runner       callRunner
	confirmErr   error
	confirmDone  bool
	cmdCompleted bool
}

func confirm(ctx context.Context, ask func(string) error, in any, c *call) error {
	if c != nil && c.confirmDone {
		return c.confirmErr
	}
	if c != nil {
		// Keep a refusal even if a middleware retries next.
		c.confirmDone = true
		c.confirmErr = Internal
	}
	var prompt string
	if confirmer, ok := in.(cliConfirmer); ok {
		prompt = confirmer.CLIConfirm(ctx)
	}
	err := ask(prompt)
	if c != nil {
		c.confirmErr = err
	}
	return err
}

func (c *call) resolve(ctx context.Context, r *resolver) (resolvedValue, error) {
	var index int
	if c.view.singleResolver == r {
		index = 0
	} else {
		index = c.view.slots[r]
	}
	slot := &c.slots[index]
	if slot.done.Load() {
		return slot.val, nil
	}
	return c.resolveSlow(ctx, r, slot)
}

func (c *call) resolveSlow(ctx context.Context, r *resolver, slot *resolverSlot) (val resolvedValue, err error) {
	slot.mu.Lock()
	if slot.done.Load() {
		val = slot.val
		slot.mu.Unlock()
		return val, nil
	}
	defer func() {
		if p := recover(); p != nil {
			slot.mu.Unlock()
			if perr, ok := p.(error); ok && errors.Is(perr, http.ErrAbortHandler) {
				panic(p)
			}
			err = newPanicError(p)
			return
		}
		slot.mu.Unlock()
	}()
	val, err = r.run(ctx, c)
	if err == nil {
		slot.val = val
		slot.done.Store(true)
	}
	return val, err
}

type stepKey struct{}

const (
	frameOpen    int32 = 0
	frameRunning int32 = 1
	frameClosing int32 = 2
	frameClosed  int32 = 3
)

// stepFrame identifies the Next owner even while deeper middleware is running.
// Its atomic state machine rejects concurrent/post-return next() calls and waits
// for any in-flight next() if the owner returns early, without mutex overhead.
type stepFrame struct {
	context.Context
	call  *call
	index int32
	state atomic.Int32
}

func (f *stepFrame) Value(key any) any {
	if _, ok := key.(stepKey); ok {
		return f
	}
	return f.Context.Value(key)
}

func releaseStepFrame(frame *stepFrame) {
	if !frame.state.CompareAndSwap(frameRunning, frameOpen) {
		frame.state.Store(frameClosed)
	}
}

func waitStepFrameClosed(frame *stepFrame) {
	for frame.state.Load() != frameClosed {
		runtime.Gosched()
	}
}

func nextAt(index int) Next {
	idx := int32(index) //nolint:gosec // G115: middleware chain depth is bounded by registered middleware count
	return func(ctx context.Context) error {
		frame, ok := ctx.(*stepFrame)
		if !ok && ctx != nil {
			frame, ok = ctx.Value(stepKey{}).(*stepFrame)
		}
		if !ok || frame.index != idx {
			return errors.New("origo: next() needs the middleware context or a context derived from it")
		}
		if !frame.state.CompareAndSwap(frameOpen, frameRunning) {
			if st := frame.state.Load(); st == frameRunning || st == frameOpen {
				return errors.New("origo: concurrent next() calls are not supported")
			}
			return errors.New("origo: next() called after middleware returned")
		}
		err := frame.call.step(ctx, index+1, frame)
		releaseStepFrame(frame)
		return err
	}
}

func (c *call) stepCommand(ctx context.Context, parentFrame *stepFrame) (err error) {
	defer func() {
		if p := recover(); p != nil {
			if perr, ok := p.(error); ok && errors.Is(perr, http.ErrAbortHandler) {
				if parentFrame != nil {
					releaseStepFrame(parentFrame)
				}
				panic(p)
			}
			err = newPanicError(p)
		}
		if err != nil {
			c.cmdCompleted = false
		}
	}()
	err = c.runner.run(ctx)
	c.cmdCompleted = err == nil
	return err
}

func (c *call) runBefores(ctx context.Context, hooks []*middleware, parentFrame *stepFrame) (out context.Context, err error) {
	defer func() {
		if p := recover(); p != nil {
			if perr, ok := p.(error); ok && errors.Is(perr, http.ErrAbortHandler) {
				if parentFrame != nil {
					releaseStepFrame(parentFrame)
				}
				panic(p)
			}
			err = newPanicError(p)
		}
	}()
	for _, hook := range hooks {
		ctx, err = hook.before(ctx, c)
		if err != nil {
			return nil, err
		}
	}
	return ctx, nil
}

func (c *call) step(ctx context.Context, index int, parentFrame *stepFrame) (err error) {
	c.cmdCompleted = false
	if index < len(c.view.befores) && len(c.view.befores[index]) > 0 {
		ctx, err = c.runBefores(ctx, c.view.befores[index], parentFrame)
		if err != nil {
			return err
		}
	}
	if index == len(c.view.mws) {
		return c.stepCommand(ctx, parentFrame)
	}
	frame := &c.stepFrames[index]
	if frame.call != nil {
		// Sequential retry of a downstream step: leave the closed frame intact
		// so any lingering goroutine from the earlier attempt still sees it closed.
		frame = &stepFrame{Context: ctx, call: c, index: int32(index)} //nolint:gosec // G115: middleware chain depth is bounded by registered middleware count
	} else {
		frame.Context = ctx
		frame.call = c
		frame.index = int32(index) //nolint:gosec // G115: middleware chain depth is bounded by registered middleware count
	}
	defer func() {
		if frame.state.Swap(frameClosing) == frameRunning {
			waitStepFrameClosed(frame)
		}
		if p := recover(); p != nil {
			if perr, ok := p.(error); ok && errors.Is(perr, http.ErrAbortHandler) {
				if parentFrame != nil {
					releaseStepFrame(parentFrame)
				}
				panic(p)
			}
			err = newPanicError(p)
		}
		if err != nil {
			c.cmdCompleted = false
		}
	}()
	return c.view.mws[index].run(frame, c, c.view.nexts[index]) //nolint:contextcheck // frame wraps caller ctx
}

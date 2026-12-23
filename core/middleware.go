package core

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"time"
)

var noInputT = reflect.TypeFor[NoInput]()

func fillPooledInput[I any](ctx context.Context, src source, c *call, plan *inputPlan, inPool *atomic.Pointer[sync.Pool]) (I, error) {
	var in I
	if plan == nil || plan.isEmpty {
		return in, nil
	}
	if plan.poolSafe {
		p, slot := getInputSlot[I](inPool)
		err := fillInputValue(ctx, src, c, slot.ptr, slot.rv, plan)
		if err == nil {
			in = slot.val
		}
		var zeroIn I
		slot.val = zeroIn
		p.Put(slot)
		return in, err
	}
	var slowIn I
	if err := fillInput(ctx, src, c, &slowIn, plan); err != nil {
		return in, err
	}
	return slowIn, nil
}

// Before adds a hook for every channel and Call. It runs in registration order
// alongside middleware, before the command. Return ctx or a context derived
// from it to continue, or a declared error to stop the downstream execution.
func (e *Ext[S]) Before[I any, L failures](f func(context.Context, I) (context.Context, Result[L])) *S {
	x := e.open()
	if x.n.closed {
		return x.self
	}
	if f == nil {
		x.n.fail("the before hook is nil")
		return x.self
	}
	inType := reflect.TypeFor[I]()
	var l L
	mw := &middleware{kind: StepBefore, fn: funcName(reflect.ValueOf(f)), at: x.n.caller(), in: inType, errs: l.list()}
	mw.before = func(ctx context.Context, c *call) (context.Context, error) {
		var in I
		if inType != noInputT {
			var err error
			in, err = fillPooledInput[I](ctx, c.src, c, mw.input, &mw.inPool)
			if err != nil {
				return nil, err
			}
		}
		// The local assignment preserves the interface identity on Go 1.27.4.
		nextCtx, failed := f(ctx, in)
		if failed != nil {
			return nil, failed
		}
		if nextCtx == nil {
			return nil, errors.New("origo: Before hook returned nil context")
		}
		return nextCtx, nil
	}
	x.n.middlewares = append(x.n.middlewares, mw)
	return x.self
}

type middleware struct {
	channel string // Empty means all channels and Call.
	kind    StepKind
	fn      string
	at      string
	in      reflect.Type
	input   *inputPlan
	errs    []Failure
	inPool  atomic.Pointer[sync.Pool]
	run     func(context.Context, *call, Next) error
	before  func(context.Context, *call) (context.Context, error)
}

func addMiddleware[S, I any, L failures](e *Ext[S], ch string, m func(context.Context, I, Next) Result[L]) *S {
	x := e.open()
	if x.n.closed {
		return x.self
	}
	if m == nil {
		x.n.fail("the middleware is nil")
		return x.self
	}
	inType := reflect.TypeFor[I]()
	var l L
	mw := &middleware{channel: ch, kind: StepWith, fn: funcName(reflect.ValueOf(m)), at: x.n.caller(), in: inType, errs: l.list()}
	if inType == noInputT {
		mw.run = func(ctx context.Context, _ *call, next Next) error {
			var in I
			// The local assignment preserves the interface identity on Go 1.27.4.
			err := m(ctx, in, next)
			return err
		}
	} else {
		mw.run = func(ctx context.Context, c *call, next Next) error {
			in, err := fillPooledInput[I](ctx, c.src, c, mw.input, &mw.inPool)
			if err != nil {
				return err
			}
			// The local assignment preserves the interface identity on Go 1.27.4.
			failed := m(ctx, in, next)
			return failed
		}
	}
	x.n.middlewares = append(x.n.middlewares, mw)
	return x.self
}

// Timeout sets a per-invocation deadline on the chain. When the deadline
// expires while the parent context is still active and downstream returns
// context.DeadlineExceeded, the invocation fails with a timeout error.
func (e *Ext[S]) Timeout(d time.Duration) *S {
	x := e.open()
	if x.n.closed {
		return x.self
	}
	if d <= 0 {
		x.n.fail("Timeout needs a positive duration")
		return x.self
	}
	mw := &middleware{
		kind: StepTimeout,
		fn:   d.String(),
		at:   x.n.caller(),
		in:   noInputT,
		errs: []Failure{requestTimeout{}},
	}
	mw.run = func(ctx context.Context, c *call, next Next) error {
		tctx, cancel := context.WithTimeout(ctx, d)
		defer cancel()
		err := next(tctx)
		if err != nil && tctx.Err() == context.DeadlineExceeded && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			var origin *Info
			if c != nil {
				origin = c.src.origin
			}
			return &Error{
				Category: CategoryTimeout,
				Code:     "timeout",
				Message:  "request timed out",
				builtin:  true,
				origin:   origin,
			}
		}
		return err
	}
	x.n.middlewares = append(x.n.middlewares, mw)
	return x.self
}

// With adds a middleware for every channel and Call. It is like a command, but it also gets next.
// A middleware may retry next sequentially. Downstream middleware and the command
// run again, successful resolver values are reused, and CLI confirmation is shared
// across attempts. Commands with side effects must account for repeated execution.
func (e *Ext[S]) With[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return addMiddleware(e, "", m)
}

// WithHTTP adds a middleware that runs, and adds inputs and errors, only on HTTP.
func (e *Ext[S]) WithHTTP[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return addMiddleware(e, "http", m)
}

// WithCLI adds a middleware that runs, and adds inputs and errors, only on the CLI.
func (e *Ext[S]) WithCLI[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return addMiddleware(e, "cli", m)
}

// WithMCP adds a middleware that runs, and adds inputs and errors, only on MCP.
func (e *Ext[S]) WithMCP[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return addMiddleware(e, "mcp", m)
}

// WithCron adds a middleware that runs, and adds inputs and errors, only on Cron.
func (e *Ext[S]) WithCron[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return addMiddleware(e, "cron", m)
}

// WithWS adds a middleware that runs, and adds inputs and errors, only on WebSocket.
func (e *Ext[S]) WithWS[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return addMiddleware(e, "ws", m)
}

// WithGRPC adds a middleware that runs, and adds inputs and errors, only on gRPC.
func (e *Ext[S]) WithGRPC[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return addMiddleware(e, "grpc", m)
}

// WithQueue adds a middleware that runs, and adds inputs and errors, only on queued jobs.
func (e *Ext[S]) WithQueue[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return addMiddleware(e, "queue", m)
}

package gowuwu

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"runtime"
	"runtime/debug"
	"sync/atomic"
)

// Call runs a command from Go code, with every rule above it and its validation. It needs no
// channel. It accepts commands added here or below, and returns their real errors. Use nil for
// NoInput. A Stream runs the command each time it is read, so some errors arrive in the loop.
//
// It doesn't work inside a command: commands share ordinary Go functions instead.
func (a *Core[S]) callFn[A AnyApp, I, O any](ctx context.Context, cmd func(*AppCtx[A, I]) (O, error), in I) (out O, err error) {
	if a.node == nil {
		return out, errors.New("gowuwu: Call needs an app made by gowuwu.New or NewApp")
	}
	if err := a.node.core.usable(); err != nil {
		return out, err
	}
	c, err := a.node.lookup(pointerTo(cmd))
	if err != nil {
		return out, err
	}
	return direct[I, O](ctx, c, in)
}

// Test runs only the command's own function: no rules and no validation. Values come from ctx,
// and Must methods work. Use Call to test everything.
func Test[A AnyApp, I, O any](ctx context.Context, cmd func(*AppCtx[A, I]) (O, error), in I) (out O, err error) {
	k := &core{}
	k.root = &node{core: k}
	c := newCommand(k.root, cmd)
	if err := errors.Join(k.errs...); err != nil {
		return out, err
	}
	c.bare = true
	k.state.Store(built)
	return direct[I, O](ctx, c, in)
}

func direct[I, O any](ctx context.Context, c *Command, in I) (out O, err error) {
	if err := c.canStart(ctx); err != nil {
		return out, err
	}
	if c.stream {
		return c.items(ctx, reflect.TypeFor[O](), reflect.ValueOf(in)).(O), nil
	}
	call := c.goCall(ctx, &in)
	if err := c.start(call); err != nil {
		return out, err
	}
	out, _ = call.Output.(O)
	return out, nil
}

// goCall is a call that starts in Go code. In a handler it gets the handler's metadata, so
// the user and the language are the same, as they are when a Wrap sets them with With.
func (c *Command) goCall(ctx context.Context, in any) *Call {
	s := &state{cmd: c, in: in}
	if h, _ := ctx.Value(callKey{}).(*Call); h != nil && h.endpoint {
		s.req.Meta = h.req.Meta
	}
	return &Call{ctx: ctx, state: s}
}

var errStopped = errors.New("the caller stopped reading the stream")

// items returns an iterator. The command runs when, and each time, the caller ranges over it.
// A caller that never does leaves nothing running.
func (c *Command) items(ctx context.Context, seq reflect.Type, input reflect.Value) any {
	return reflect.MakeFunc(seq, func(args []reflect.Value) []reflect.Value {
		yield, stopped := args[0], false
		in := reflect.New(input.Type()) // each run has its own copy
		in.Elem().Set(input)
		call := c.goCall(ctx, in.Interface())
		call.send = func(item any) error {
			if stopped {
				return errStopped
			}
			if !call.loopBody(yield, item) {
				stopped = true
				return errStopped
			}
			return nil
		}
		switch err := c.start(call); {
		case err == nil:
		case !stopped:
			yield.Call([]reflect.Value{reflect.Zero(c.out), reflect.ValueOf(&err).Elem()})
		case !errors.Is(err, errStopped): // nobody else can see it
			slog.Error("a stream failed after its caller stopped reading", "command", c.label(), "error", err)
		}
		return nil
	}).Interface()
}

// loopBody runs the body of the caller's loop. It isn't part of the command. canRecover
// looks for this function.
//
//go:noinline
func (c *Call) loopBody(yield reflect.Value, item any) bool {
	c.looping = true // not reset if the body panics
	more := yield.Call([]reflect.Value{reflect.ValueOf(item), reflect.Zero(errorT)})[0].Bool()
	c.looping = false
	return more
}

// ---- starting a command ------------------------------------------------------

const (
	manyRunning = 100   // only then is it worth looking at the stack
	maxFrames   = 2_000 // with so many running, a goroutine this deep is calling itself
)

var running atomic.Int64

// canStart is what channels and Go code must pass before a command runs. A context from a
// command never works, not even after its end: otherwise the answer would depend on timing.
func (c *Command) canStart(ctx context.Context) error {
	if err := c.node.core.usable(); err != nil {
		return err
	}
	if ctx == nil {
		return errors.New("gowuwu: the context is nil")
	}
	if outer, _ := ctx.Value(callKey{}).(*Call); outer != nil && outer.state != nil && !outer.endpoint {
		return fmt.Errorf("gowuwu: %s can't run with a context from %s: commands can't call commands, so put the shared code in a Go function (a background worker needs its own context)",
			c.label(), outer.cmd.label())
	}
	return nil
}

// start runs the whole pipeline. Channels, Call and Test all use it.
//
//go:noinline
func (c *Command) start(call *Call) (err error) {
	if err := c.canStart(call.ctx); err != nil {
		return err
	}
	// A rule that starts its own command with context.Background() can't be seen above. Go
	// can't recover from a full stack, so stop long before that.
	defer running.Add(-1)
	if running.Add(1) > manyRunning && runtime.Callers(maxFrames, make([]uintptr, 1)) > 0 {
		return fmt.Errorf("gowuwu: %s keeps calling itself: commands can't call commands, not even with another context", c.label())
	}
	call.root = &store{owner: call.state, m: map[any]*entry{}}
	defer func() {
		if s := call.stopped.Swap(ended); s != nil && err == nil {
			err = s.err
		}
	}()
	if err := c.invoke(call, 0); err != nil {
		return err
	}
	if !c.stream && c.out != nil && reflect.TypeOf(call.Output) != c.out {
		return fmt.Errorf("a wrapper replaced the output %v with %T", c.out, call.Output)
	}
	return nil
}

func (c *Command) label() string {
	if c.Name == "" {
		return "this command"
	}
	return c.Name
}

// ---- stopping a command ------------------------------------------------------

// Stop ends the command that is running in ctx, as if it had returned err. Must methods use
// it. ctx is c, or any context made from it. Wraps see err as a normal error.
//
// In another goroutine, Stop ends that goroutine, with its defers. It also cancels c, so the
// rest of the command ends at its next use of c, and the command returns err. A panic there
// would end the whole program.
func Stop(ctx context.Context, err error) {
	if err == nil {
		err = errors.New("gowuwu: Stop needs an error")
	}
	c, _ := ctx.Value(callKey{}).(*Call)
	if c == nil || c.state == nil {
		panic(&stop{err: err})
	}
	command := &c.stopped
	if c.try != nil {
		command = &c.try.stopped
	}
	s := &stop{err, c.state, command}
	live, first := false, false
	if e := c.computing; e != nil {
		s.mark = &e.stopped
		live, first = s.mark.add(s)
	}
	if !live { // also if the value has ended, but returned something that uses its c later
		s.mark = command
		live, first = s.mark.add(s)
	}
	catch, panicking := canRecover()
	if catch {
		if panicking && first { // Go can't give us the first panic, but its line is in the stack
			slog.Error("a Must method stopped a command in a defer during a panic, which is lost unless it was recovered", "command", c.cmd.label(), "error", err, "stack", string(debug.Stack()))
		}
		panic(s)
	}
	if !live {
		slog.Error("a goroutine was stopped after its command had ended", "command", c.cmd.label(), "error", err)
	} else if c.try != nil {
		c.try.cancel(err)
	}
	runtime.Goexit()
}

// stop is what Stop panics with. Its mark makes the command, or the value, return err even
// if the panic is lost, in another goroutine or in a recover that isn't the framework's.
type stop struct {
	err  error
	of   *state
	mark *mark
}

// mark holds the first stop of a value, a try or a whole call, or ended.
type mark struct{ atomic.Pointer[stop] }

var ended = new(stop)

// add reports whether m hasn't ended, and whether s is its first stop.
func (m *mark) add(s *stop) (live, first bool) {
	if m.CompareAndSwap(nil, s) {
		return true, true
	}
	return m.Load() != ended, false
}

// take returns the stop, if there is one, and clears it.
func (m *mark) take() *stop {
	if s := m.Load(); s != nil && s != ended && m.CompareAndSwap(s, nil) {
		return s
	}
	return nil
}

// failure is the error for a recovered r, or for lost: a stop whose panic didn't get here.
func failure(r any, lost *stop, by *state, where string) error {
	if s, ok := r.(*stop); ok {
		if s.of == by && s.mark != nil {
			s.mark.CompareAndSwap(s, nil) // it is a normal error now
		}
		return s.err
	}
	if r == nil && lost == nil {
		return nil
	}
	err := fmt.Errorf("panic%s: %v\n%s", where, r, debug.Stack())
	if lost == nil {
		return err
	}
	if r != nil {
		slog.Error("a panic after a Must method had stopped the command", "error", err)
	}
	return lost.err
}

func (s *stop) Error() string { return "gowuwu: stopped: " + s.err.Error() }
func (s *stop) Unwrap() error { return s.err }

// The functions that canRecover looks for. It can't use their names, because Go changes a
// package's name there if its path ends with a dot and more, such as gowuwu.dev.
var atLoop, atStart, atInvoke, atCompute, atDeliver uintptr

func init() {
	addr := func(f any) uintptr { return runtime.FuncForPC(reflect.ValueOf(f).Pointer()).Entry() }
	atLoop, atStart, atInvoke = addr((*Call).loopBody), addr((*Command).start), addr((*Command).invoke)
	atCompute, atDeliver = addr((*entry).compute), addr(deliver)
}

// canRecover reports whether a panic here reaches code that turns it into an error: a
// command, a value, or the reader of an iter.Pull. It also reports a panic on the way there.
func canRecover() (catch, panicking bool) {
	pcs := make([]uintptr, 64)
	loops := 0 // each one hides the command that it reads, up to its start
	for skip := 2; ; skip += len(pcs) {
		n := runtime.Callers(skip, pcs)
		frames := runtime.CallersFrames(pcs[:n])
		for {
			f, more := frames.Next()
			switch {
			case f.Function == "runtime.gopanic":
				panicking = true
			case f.Function == "runtime.corostart":
				return true, panicking
			case f.Func == nil: // inlined
			case f.Entry == atLoop:
				loops++
			case f.Entry == atStart:
				loops = max(loops-1, 0)
			case f.Entry == atInvoke || f.Entry == atCompute || f.Entry == atDeliver:
				if loops == 0 {
					return true, panicking
				}
			}
			if !more {
				break
			}
		}
		if n < len(pcs) {
			return false, false
		}
	}
}

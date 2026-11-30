package gowuwu

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"runtime"
)

// Value is something an extension knows about each call, such as the language or the user.
// Each Value is its own key, so two extensions can use the same Go type.
type Value[T any] struct {
	name string
	f    func(*Call) (T, error)
}

// NewValue makes a Value. f runs when the value is first read, at most once per call.
func NewValue[T any](f func(*Call) (T, error)) *Value[T] {
	_, file, line, _ := runtime.Caller(1)
	return &Value[T]{fmt.Sprintf("value %v (%s:%d)", reflect.TypeFor[T](), filepath.Base(file), line), f}
}

var errNoCall = errors.New("no command is running in this context")

// Get reads the value. ctx is c, or any context made from it. Goroutines can call it.
func (v *Value[T]) Get(ctx context.Context) (T, error) {
	var zero T
	if g, ok := ctx.Value(v).(given[T]); ok {
		return g.v, nil
	}
	c, _ := ctx.Value(callKey{}).(*Call)
	if c == nil || c.state == nil {
		return zero, fmt.Errorf("%s: %w", v.name, errNoCall)
	}
	s, _ := ctx.Value(storeKey{}).(*store)
	if s == nil || s.owner != c.state { // set by With before this call, or in another one
		s = c.root
	}
	x, err := c.get(s, v, v.name, func(c *Call) (any, error) { return v.f(c) })
	t, _ := x.(T)
	return t, err
}

// Must is Get, but stops the command if there is an error. See Stop.
func (v *Value[T]) Must(ctx context.Context) T {
	t, err := v.Get(ctx)
	if err != nil {
		Stop(ctx, err)
	}
	return t
}

// With sets the value for everything that uses the returned context: a Call, everything
// below a Wrap, or a unit test. Values that depend on it are computed again there.
func (v *Value[T]) With(ctx context.Context, t T) context.Context {
	s := &store{m: map[any]*entry{}}
	if c, _ := ctx.Value(callKey{}).(*Call); c != nil {
		s.owner = c.state
	}
	s.ctx = context.WithValue(context.WithValue(ctx, v, given[T]{t}), storeKey{}, s)
	return s.ctx
}

type (
	given[T any] struct{ v T }
	callKey      struct{}
	storeKey     struct{}
	inputKey     struct{}
)

// store has the computed values of a call, or of the part of it below a With.
type store struct {
	owner *state
	ctx   context.Context // set by With
	m     map[any]*entry
}

// entry is one value, or the input. Everything except v, err and stopped is protected by the
// call's mutex.
type entry struct {
	key     any
	name    string
	v       any
	err     error
	done    chan struct{}
	asks    []*entry // what its function has asked for
	parent  *entry   // what asked for it first
	stopped mark
}

func (e *entry) finished() bool {
	select {
	case <-e.done:
		return true
	default:
		return false
	}
}

// needs reports whether e is waiting for target.
func (e *entry) needs(target *entry) bool {
	if e == target {
		return true
	}
	for _, a := range e.asks {
		if !a.finished() && a.needs(target) {
			return true
		}
	}
	return false
}

func (c *Call) get(s *store, key any, name string, f func(*Call) (any, error)) (any, error) {
	c.mu.Lock()
	for p := c.computing; p != nil; p = p.parent { // also through a With
		if p.key == key {
			c.mu.Unlock()
			return nil, fmt.Errorf("the %s needs itself", name)
		}
	}
	e := s.m[key]
	first := e == nil
	if first {
		e = &entry{key: key, name: name, done: make(chan struct{}), parent: c.computing}
		s.m[key] = e
	}
	if c.computing != nil {
		if !e.finished() && e.needs(c.computing) {
			c.mu.Unlock()
			return nil, fmt.Errorf("the %s and the %s need each other", c.computing.name, name)
		}
		c.computing.asks = append(c.computing.asks, e)
	}
	c.mu.Unlock()
	if first {
		base := s.ctx
		if base == nil {
			base = c.ctx // not the reader's own: cancelling one reader must not spoil the value for the others
			if c.try != nil {
				base = c.try.outer
			}
		}
		e.compute(&Call{ctx: base, state: c.state, computing: e}, f)
		return e.v, e.err
	}
	<-e.done // not ctx.Done: a value that can't fail must not come back empty
	return e.v, e.err
}

//go:noinline
func (e *entry) compute(c *Call, f func(*Call) (any, error)) {
	e.err = fmt.Errorf("the function of the %s never returned", e.name)
	defer close(e.done)
	defer func() {
		r, lost := recover(), e.stopped.Swap(ended)
		err := failure(r, lost, c.state, " in the "+e.name)
		if err != nil {
			e.v, e.err = nil, err
		}
		if _, ok := r.(*stop); r != nil && lost == nil && !ok {
			slog.Error("value failed", "error", err) // the reader may ignore the error
		}
	}()
	e.v, e.err = f(c)
}

// ---- values on c -----------------------------------------------------------

// Ctx returns the running command, for an extension method used as c.Ext().Method().
func (e Ext[S]) Ctx() *Call {
	if e.call == nil {
		panic(fmt.Sprintf("gowuwu: this %v isn't c.Ext(): values exist only inside a command (in a test, use gowuwu.Test)", reflect.TypeFor[S]()))
	}
	return e.call
}

// AnyApp accepts the user's App type.
type AnyApp interface{ isApp() }

func (Core[S]) isApp() {}

// NoApp is the App of a plain Ctx. It has no methods.
type NoApp struct{}

func (NoApp) isApp() {}

// bindExt connects the extensions in app to a running command.
func bindExt(app reflect.Value, call *Call) {
	for i := range app.NumField() {
		if app.Type().Field(i).IsExported() {
			if b, ok := app.Field(i).Addr().Interface().(binder); ok {
				b.bindCall(call)
			}
		}
	}
}

func (e *Ext[S]) bindCall(call *Call) { e.call = call }

var extMethods = reflect.TypeFor[Ext[int]]()

// hasValues reports whether the extension type t has value methods. They have value receivers.
func hasValues(t reflect.Type) bool {
	if t.PkgPath() == pkgPath || !reflect.PointerTo(t).Implements(binderT) {
		return false
	}
	for m := range t.Methods() {
		if _, own := extMethods.MethodByName(m.Name); !own {
			return true
		}
	}
	return false
}

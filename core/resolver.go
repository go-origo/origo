package core

import (
	"context"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/go-origo/origo/internal/channel"
)

type resolverKey struct {
	ext string
	t   reflect.Type
}

type resolver struct {
	key    resolverKey
	fn     string // empty for Decorate
	at     string
	in     reflect.Type
	input  *inputPlan
	errs   []Failure
	inPool atomic.Pointer[sync.Pool]
	run    func(context.Context, *call) (resolvedValue, error)
	late   bool // LateResolver: its input may fail to bind without failing the call
}

// Choose once by kind so named scalars use the same unboxed slots as builtins.
func resolverPacker[V any]() func(V) resolvedValue {
	t := reflect.TypeFor[V]()
	switch t.Kind() {
	case reflect.String:
		return func(v V) resolvedValue { return resolvedValue{kind: resolvedString, str: reflect.ValueOf(v).String()} }
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return func(v V) resolvedValue { return resolvedValue{kind: resolvedInt, i64: reflect.ValueOf(v).Int()} }
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return func(v V) resolvedValue { return resolvedValue{kind: resolvedUint, u64: reflect.ValueOf(v).Uint()} }
	case reflect.Bool:
		return func(v V) resolvedValue { return resolvedValue{kind: resolvedBool, b: reflect.ValueOf(v).Bool()} }
	default:
		return func(v V) resolvedValue {
			rv := reflect.ValueOf(v)
			if !rv.IsValid() {
				rv = reflect.Zero(t)
			}
			return resolvedValue{kind: resolvedReflect, rv: rv}
		}
	}
}

// Resolver registers a function for an ext field with the given name and output type.
func (e *Ext[S]) Resolver[I, V any, L failures](name string, f func(context.Context, I) (V, Result[L])) {
	n := e.change()
	if f == nil {
		n.fail("the resolver is nil")
		return
	}
	key := resolverKey{name, reflect.TypeFor[V]()}
	if name == "" {
		n.fail("Resolver needs a name")
		return
	}
	if prev := n.resolvers[key]; prev != nil {
		n.fail("only one can give ext:%q of type %v: already registered at %s", name, key.t, prev.at)
		return
	}
	inType := reflect.TypeFor[I]()
	var l L
	r := &resolver{key: key, fn: funcName(reflect.ValueOf(f)), at: n.caller(), in: inType, errs: l.list()}
	pack := resolverPacker[V]()
	r.run = func(ctx context.Context, c *call) (resolvedValue, error) {
		var in I
		if inType != noInputT {
			var err error
			in, err = fillPooledInput[I](ctx, c.src, c, r.input, &r.inPool)
			if err != nil {
				return resolvedValue{}, err
			}
		}
		// The local assignment preserves the interface identity on Go 1.27.4.
		v, failed := f(ctx, in)
		if failed != nil {
			return resolvedValue{}, failed
		}
		return pack(v), nil
	}
	n.resolvers[key] = r
	n.resolverList = append(n.resolverList, r)
}

// LateResolver is Resolver for a first-party extension that binds the input itself, when
// and if it needs it, and decides what an input that does not bind means. Only the
// resolvers of the same call can use bind.
func LateResolver[I, V any](_ channel.Key, app *App, name string, f func(bind func(context.Context) (I, error)) V) {
	n := app.change()
	key := resolverKey{name, reflect.TypeFor[V]()}
	if prev := n.resolvers[key]; prev != nil {
		n.fail("only one can give ext:%q of type %v: already registered at %s", name, key.t, prev.at)
		return
	}
	r := &resolver{key: key, at: n.caller(), in: reflect.TypeFor[I](), late: true}
	pack := resolverPacker[V]()
	r.run = func(_ context.Context, c *call) (resolvedValue, error) {
		return pack(f(func(ctx context.Context) (I, error) {
			// The local assignment preserves the interface identity on Go 1.27.4.
			in, err := fillPooledInput[I](ctx, c.src, c, r.input, &r.inPool)
			return in, err
		})), nil
	}
	n.resolvers[key] = r
	n.resolverList = append(n.resolverList, r)
}

// BeforeResolving is Before for a first-party extension that must run the resolver of
// ext:name and type V ahead of everything after the hook. resolve does so, and only
// reports false in a view that does not use the resolver: an input of the hook would make
// every command use it, with what it reads from the request.
func BeforeResolving[V any](_ channel.Key, app *App, name string, f func(ctx context.Context, resolve func(context.Context) (used bool, err error)) (context.Context, error)) {
	key := resolverKey{name, reflect.TypeFor[V]()}
	n := app.open().n
	n.middlewares = append(n.middlewares, &middleware{
		kind: StepBefore, fn: funcName(reflect.ValueOf(f)), at: n.caller(), in: noInputT,
		before: func(ctx context.Context, c *call) (context.Context, error) {
			return f(ctx, func(ctx context.Context) (bool, error) {
				r := n.resolvers[key]
				if _, used := c.view.slots[r]; !used {
					return false, nil
				}
				_, err := c.resolve(ctx, r)
				return true, err
			})
		},
	})
}

// Decorate registers a constant value resolver for an ext field with the given name and type.
func (e *Ext[S]) Decorate[V any](name string, value V) {
	n := e.change()
	key := resolverKey{name, reflect.TypeFor[V]()}
	if name == "" {
		n.fail("Resolver needs a name")
		return
	}
	if prev := n.resolvers[key]; prev != nil {
		n.fail("only one can give ext:%q of type %v: already registered at %s", name, key.t, prev.at)
		return
	}
	pack := resolverPacker[V]()
	val := pack(value)
	r := &resolver{
		key: key,
		at:  n.caller(),
		in:  noInputT,
		run: func(context.Context, *call) (resolvedValue, error) {
			return val, nil
		},
	}
	n.resolvers[key] = r
	n.resolverList = append(n.resolverList, r)
}

package core

import (
	"context"
	"reflect"
	"sync"
	"sync/atomic"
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

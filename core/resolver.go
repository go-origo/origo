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
	at     string
	in     reflect.Type
	input  *inputPlan
	errs   []Failure
	inPool atomic.Pointer[sync.Pool]
	run    func(context.Context, *call) (resolvedValue, error)
}

func packResolvedString(v string) resolvedValue { return resolvedValue{kind: resolvedString, str: v} }
func packResolvedInt(v int) resolvedValue       { return resolvedValue{kind: resolvedInt, i64: int64(v)} }
func packResolvedInt64(v int64) resolvedValue   { return resolvedValue{kind: resolvedInt, i64: v} }
func packResolvedUint64(v uint64) resolvedValue { return resolvedValue{kind: resolvedUint, u64: v} }
func packResolvedBool(v bool) resolvedValue     { return resolvedValue{kind: resolvedBool, b: v} }

func scalarResolverRun[I, V any, L failures](
	inType reflect.Type,
	r *resolver,
	fn func(context.Context, I) (V, Result[L]),
	pack func(V) resolvedValue,
) func(context.Context, *call) (resolvedValue, error) {
	if inType == noInputT {
		return func(ctx context.Context, _ *call) (resolvedValue, error) {
			var in I
			// The local assignment preserves the interface identity on Go 1.27.4.
			v, failed := fn(ctx, in)
			if failed != nil {
				return resolvedValue{}, failed
			}
			return pack(v), nil
		}
	}
	return func(ctx context.Context, c *call) (resolvedValue, error) {
		in, err := fillResolverInput[I](ctx, c, r)
		if err != nil {
			return resolvedValue{}, err
		}
		// The local assignment preserves the interface identity on Go 1.27.4.
		v, failed := fn(ctx, in)
		if failed != nil {
			return resolvedValue{}, failed
		}
		return pack(v), nil
	}
}

func fillResolverInput[I any](ctx context.Context, c *call, r *resolver) (I, error) {
	var in I
	if r.input == nil || r.input.isEmpty {
		return in, nil
	}
	if r.input.poolSafe {
		p, slot := getInputSlot[I](&r.inPool)
		err := fillInputValue(ctx, c.src, c, slot.ptr, slot.rv, r.input)
		if err == nil {
			in = slot.val
		}
		var zeroIn I
		slot.val = zeroIn
		p.Put(slot)
		return in, err
	}
	var slowIn I
	if err := c.fill(ctx, &slowIn, r.input); err != nil {
		return in, err
	}
	return slowIn, nil
}

// Resolver registers a function for an ext field with the given name and output type.
func (e *Ext[S]) Resolver[I, V any, L failures](name string, f func(context.Context, I) (V, Result[L])) {
	n := e.change()
	if f == nil {
		n.fail("the resolver is nil")
		return
	}
	valType := reflect.TypeFor[V]()
	key := resolverKey{name, valType}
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
	r := &resolver{key: key, at: n.caller(), in: inType, errs: l.list()}
	switch sf := any(f).(type) {
	case func(context.Context, I) (string, Result[L]):
		r.run = scalarResolverRun(inType, r, sf, packResolvedString)
	case func(context.Context, I) (int, Result[L]):
		r.run = scalarResolverRun(inType, r, sf, packResolvedInt)
	case func(context.Context, I) (int64, Result[L]):
		r.run = scalarResolverRun(inType, r, sf, packResolvedInt64)
	case func(context.Context, I) (uint64, Result[L]):
		r.run = scalarResolverRun(inType, r, sf, packResolvedUint64)
	case func(context.Context, I) (bool, Result[L]):
		r.run = scalarResolverRun(inType, r, sf, packResolvedBool)
	default:
		if valType.Kind() == reflect.Interface {
			zeroVal := reflect.Zero(valType)
			if inType == noInputT {
				r.run = func(ctx context.Context, _ *call) (resolvedValue, error) {
					var in I
					// The local assignment preserves the interface identity on Go 1.27.4.
					v, failed := f(ctx, in)
					if failed != nil {
						return resolvedValue{}, failed
					}
					if rv := reflect.ValueOf(v); rv.IsValid() {
						return resolvedValue{kind: resolvedReflect, rv: rv}, nil
					}
					return resolvedValue{kind: resolvedReflect, rv: zeroVal}, nil
				}
			} else {
				r.run = func(ctx context.Context, c *call) (resolvedValue, error) {
					in, err := fillResolverInput[I](ctx, c, r)
					if err != nil {
						return resolvedValue{}, err
					}
					// The local assignment preserves the interface identity on Go 1.27.4.
					v, failed := f(ctx, in)
					if failed != nil {
						return resolvedValue{}, failed
					}
					if rv := reflect.ValueOf(v); rv.IsValid() {
						return resolvedValue{kind: resolvedReflect, rv: rv}, nil
					}
					return resolvedValue{kind: resolvedReflect, rv: zeroVal}, nil
				}
			}
		} else {
			if inType == noInputT {
				r.run = func(ctx context.Context, _ *call) (resolvedValue, error) {
					var in I
					// The local assignment preserves the interface identity on Go 1.27.4.
					v, failed := f(ctx, in)
					if failed != nil {
						return resolvedValue{}, failed
					}
					return resolvedValue{kind: resolvedReflect, rv: reflect.ValueOf(v)}, nil
				}
			} else {
				r.run = func(ctx context.Context, c *call) (resolvedValue, error) {
					in, err := fillResolverInput[I](ctx, c, r)
					if err != nil {
						return resolvedValue{}, err
					}
					// The local assignment preserves the interface identity on Go 1.27.4.
					v, failed := f(ctx, in)
					if failed != nil {
						return resolvedValue{}, failed
					}
					return resolvedValue{kind: resolvedReflect, rv: reflect.ValueOf(v)}, nil
				}
			}
		}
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
	var val resolvedValue
	switch v := any(value).(type) {
	case string:
		val = packResolvedString(v)
	case int:
		val = packResolvedInt(v)
	case int64:
		val = packResolvedInt64(v)
	case uint64:
		val = packResolvedUint64(v)
	case bool:
		val = packResolvedBool(v)
	default:
		val = resolvedValue{kind: resolvedReflect, rv: reflect.ValueOf(&value).Elem()}
	}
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

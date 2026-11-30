package gowuwu

import (
	"fmt"
	"reflect"
	"slices"

	"github.com/gowuwu/gowuwu/internal/channel"
)

// Use adds an extension: a function that can do here everything that an app can do. It takes
// a *gowuwu.App, or its own App type with the extensions it needs. Build fails if the app
// doesn't have them.
func (a *Core[S]) Use[P any, PP AppType[P]](extension func(PP)) *S {
	if app := as[P, PP](a.open()); app != nil {
		extension(PP(app))
	}
	return a.self
}

// Core repeats what extensions need from Ext. Otherwise these would be ambiguous in an App with
// more than one extension.
func (a *Core[S]) Wrap[A AnyApp, I any](rule func(c *AppCtx[A, I], next Next) error, errs ...Failure) *S {
	return a.Ext.Wrap(rule, errs...)
}

func (a *Core[S]) Config[T any]() T       { return a.Ext.Config[T]() }
func (a *Core[S]) Set(v any) *S           { return a.Ext.Set(v) }
func (a *Core[S]) Find[T any]() (T, bool) { return a.Ext.Find[T]() }
func (a *Core[S]) All[T any]() []T        { return a.Ext.All[T]() }
func (a *Core[S]) Fail(text string) *S    { return a.Ext.Fail(text) }

// Config returns the T given to NewApp, or an empty one.
func (e *Ext[S]) Config[T any]() T {
	if e.call != nil {
		return e.call.Config[T]()
	}
	k, t := e.made().core, reflect.TypeFor[T]()
	if k.state.Load() == open {
		delete(k.unused, t)
	}
	c, _ := k.configs[t].(T)
	return c
}

func (c *Call) Config[T any]() (cfg T) {
	if c != nil && c.state != nil && c.cmd != nil {
		cfg, _ = c.cmd.node.core.configs[reflect.TypeFor[T]()].(T)
	}
	return
}

func hasChain(ext, app reflect.Type) bool {
	for m := range reflect.PointerTo(ext).Methods() {
		if m.Type.NumOut() == 1 && m.Type.Out(0) == reflect.PointerTo(app) {
			return true
		}
	}
	return false
}

// ---- output ----------------------------------------------------------------

// result is the part of an output that every channel gets.
type result struct {
	typ   reflect.Type // nil without a result
	index []int        // the field with result:"*". Empty if it is the whole output
}

// resultOf reads the tags of an output. Either no field has one, and the whole output is the
// result, or they all do. Otherwise a forgotten tag could send a token to the client.
func resultOf(t reflect.Type) (result, error) {
	whole := result{typ: t}
	if t.Kind() != reflect.Struct || custom(t) && clean(t) {
		return whole, nil
	}
	var r result
	var untagged []string
	tags := false
	var walk func(t reflect.Type, at []int) error
	walk = func(in reflect.Type, at []int) error {
		for i := range in.NumField() {
			f := in.Field(i)
			idx := append(slices.Clone(at), i)
			if err := channel.Check(f.Tag, channel.Output); err != nil {
				return fmt.Errorf("%v.%s: %w", t, f.Name, err)
			}
			kind, _, tagged := channel.Tag(f.Tag, "http")
			_, isResult := f.Tag.Lookup("result")
			switch {
			case tagged && isResult:
				return fmt.Errorf("%v.%s has both result:\"*\" and http:%q: keep one", t, f.Name, f.Tag.Get("http"))
			case (tagged || isResult) && !f.IsExported():
				return fmt.Errorf("%v.%s has a tag, so it must be exported", t, f.Name)
			case isResult && r.typ != nil:
				return fmt.Errorf("%v has two result:\"*\" fields", t)
			case isResult && replyTags(f.Type):
				return fmt.Errorf("%v.%s is the whole result, so the tags inside %v would be ignored: move those fields to %v", t, f.Name, f.Type, t)
			case isResult:
				r, tags = result{f.Type, idx}, true
			case kind == "status" && f.Type.Kind() != reflect.Int:
				return fmt.Errorf("%v.%s must be an int", t, f.Name)
			case tagged:
				tags = true
			case !f.IsExported() && !f.Anonymous || f.Tag.Get("json") == "-":
			case isCookie(f.Type):
				return fmt.Errorf("%v.%s is a cookie: add http:\"header=Set-Cookie\"", t, f.Name)
			case f.Anonymous && f.Type.Kind() == reflect.Struct && !clean(f.Type):
				if err := walk(f.Type, idx); err != nil {
					return err
				}
			default:
				untagged = append(untagged, f.Name)
			}
		}
		return nil
	}
	if err := walk(t, nil); err != nil {
		return whole, err
	}
	switch {
	case !tags:
		return whole, nil
	case custom(t):
		return whole, fmt.Errorf("%v has its own JSON, so its tags would be ignored: don't embed a type such as time.Time, give the field a name", t)
	case len(untagged) > 0:
		return whole, fmt.Errorf("%v.%s has no tag, but other fields do: add result:\"*\" if it is the result, or the tag of a channel", t, untagged[0])
	}
	return r, nil
}

func isCookie(t reflect.Type) bool { return t.PkgPath() == "net/http" && t.Name() == "Cookie" }

// clean reports whether no field of t has a tag that matters in an output.
func clean(t reflect.Type) bool {
	for f := range t.Fields() {
		_, isResult := f.Tag.Lookup("result")
		if isResult || channel.Tagged(f.Tag) || channel.Check(f.Tag, channel.Output) != nil || isCookie(f.Type) ||
			f.Anonymous && f.Type.Kind() == reflect.Struct && !clean(f.Type) {
			return false
		}
	}
	return true
}

// replyTags reports whether t, or the items of a list of t, has tags for a reply.
func replyTags(t reflect.Type) bool {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return false
	}
	for f := range t.Fields() {
		kind, _, _ := channel.Tag(f.Tag, "http")
		_, isResult := f.Tag.Lookup("result")
		if isResult || kind == "header" || kind == "status" || f.Anonymous && replyTags(f.Type) {
			return true
		}
	}
	return false
}

func (r result) of(out any) any {
	switch {
	case out == nil || r.typ == nil:
		return nil
	case r.index == nil:
		return out
	}
	return reflect.ValueOf(out).FieldByIndex(r.index).Interface()
}

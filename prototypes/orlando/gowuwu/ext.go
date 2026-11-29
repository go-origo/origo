package gowuwu

import (
	"context"
	"fmt"
	"reflect"
	"slices"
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

// Wrap runs w around every command here and below, on every channel and in every Call. errs
// are the errors that w can return.
func (e *Ext[S]) Wrap(w Wrapper, errs ...Failure) *S {
	n := e.open()
	var public []*Error
	for _, err := range errs {
		public = append(public, n.declare(err))
	}
	n.each = append(n.each, func(c *Command) error {
		c.Wrap(w)
		for _, e := range public {
			c.addError(e)
		}
		return nil
	})
	return e.self
}

// Core repeats what extensions need from Ext. Otherwise these would be ambiguous in an App with
// more than one extension.
func (a *Core[S]) Wrap(w Wrapper, errs ...Failure) *S { return a.Ext.Wrap(w, errs...) }
func (a *Core[S]) Link(channel, address string) *S    { return a.Ext.Link(channel, address) }
func (a *Core[S]) Config[T any]() T                   { return a.Ext.Config[T]() }
func (a *Core[S]) Set(v any) *S                       { return a.Ext.Set(v) }
func (a *Core[S]) Find[T any]() (T, bool)             { return a.Ext.Find[T]() }
func (a *Core[S]) All[T any]() []T                    { return a.Ext.All[T]() }
func (a *Core[S]) Fail(text string) *S                { return a.Ext.Fail(text) }

// Link is a command connected to a channel.
type Link struct {
	*Command
	Channel, Address string
}

// Run runs the command for this channel. send gets the body, or each item of a stream.
func (l *Link) Run(ctx context.Context, req Request, send func(body any) error) error {
	req.Channel = l.Channel
	if send == nil {
		send = func(any) error { return nil }
	}
	return l.Command.Run(ctx, req, send)
}

// JSON is a request whose input is a JSON object.
func (l *Link) JSON(data []byte) Request { return Request{Read: ReadJSON(data, l.Fields)} }

// Link connects this command to a channel. Without an address, it is the command's name.
func (e *Ext[S]) Link(channel, address string) *S {
	n := e.open()
	if n.cmd == nil {
		n.fail("%s: %s must be called on a command, after Add", n.core.caller(), n.core.method())
		return e.self
	}
	n.each = append(n.each, func(c *Command) error {
		if address == "" {
			c.Expose(channel, c.Name)
		} else {
			c.Expose(channel, address)
		}
		return nil
	})
	return e.self
}

// Links lists the commands below that are connected to a channel. It is empty before Build.
func (a *Core[S]) Links(channel string) (links []*Link) {
	for _, c := range a.Commands() {
		if address, ok := c.Exposed(channel); ok {
			links = append(links, &Link{c, channel, address})
		}
	}
	return links
}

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

type body struct {
	typ    reflect.Type // nil without a body
	index  []int        // the one field that is the whole body
	fields [][]int      // or the fields that make it
	all    bool         // or the output itself
}

func bodyPlan(t reflect.Type) (body, error) {
	if t.Kind() != reflect.Struct || custom(t) && t.NumField() == 0 {
		return body{typ: t, all: true}, nil
	}
	var b body
	var fields []reflect.StructField
	detail := false
	seen := map[string]bool{}
	var walk func(t reflect.Type, at []int) error
	walk = func(t reflect.Type, at []int) error {
		for i := range t.NumField() {
			f := t.Field(i)
			idx := append(slices.Clone(at), i)
			_, status := f.Tag.Lookup("status")
			_, header := f.Tag.Lookup("header")
			switch {
			case status || header:
				detail = true
			case f.Tag.Get("body") == "*":
				if b.index != nil {
					return fmt.Errorf("%v has two body:\"*\" fields", t)
				}
				b.index, b.typ, detail = idx, f.Type, true
			case !f.IsExported() && !f.Anonymous || f.Tag.Get("json") == "-":
			case f.Type.PkgPath() == "net/http" && f.Type.Name() == "Cookie":
				return fmt.Errorf("%v.%s is a cookie: add header:\"Set-Cookie\"", t, f.Name)
			case f.Anonymous && f.Type.Kind() == reflect.Struct && custom(f.Type):
				return fmt.Errorf("%v.%s has its own JSON, so its fields can't be mixed: give it a name and body:\"*\"", t, f.Name)
			case f.Anonymous && f.Type.Kind() == reflect.Struct:
				if err := walk(f.Type, idx); err != nil {
					return err
				}
			default:
				if seen[camel(f.Name)] {
					return fmt.Errorf("%v has two body fields called %s", t, f.Name)
				}
				seen[camel(f.Name)] = true
				f.Anonymous, f.Offset, f.Index = false, 0, nil
				fields, b.fields = append(fields, f), append(b.fields, idx)
			}
		}
		return nil
	}
	if custom(t) {
		return body{typ: t, all: true}, nil
	}
	if err := walk(t, nil); err != nil {
		return body{typ: t, all: true}, err
	}
	switch {
	case !detail:
		return body{typ: t, all: true}, nil
	case b.index != nil && len(fields) > 0:
		return b, fmt.Errorf("%v has a body:\"*\" field, so %s can't be in the body too", t, fields[0].Name)
	case b.index != nil:
		return b, nil
	case len(fields) == 0:
		return body{}, nil
	}
	// One embedded struct and nothing else: keep its own type, and its name in OpenAPI.
	first := b.fields[0][0]
	if t.Field(first).Anonymous && !slices.ContainsFunc(b.fields, func(i []int) bool { return i[0] != first }) && clean(t.Field(first).Type) {
		return body{typ: t.Field(first).Type, index: []int{first}}, nil
	}
	b.typ = reflect.StructOf(fields)
	return b, nil
}

// clean reports whether every field of t is part of the body.
func clean(t reflect.Type) bool {
	for f := range t.Fields() {
		_, status := f.Tag.Lookup("status")
		_, header := f.Tag.Lookup("header")
		if status || header || f.Anonymous && f.Type.Kind() == reflect.Struct && !clean(f.Type) {
			return false
		}
	}
	return true
}

func (b body) of(out any) any {
	switch {
	case out == nil || b.typ == nil:
		return nil
	case b.all:
		return out
	case b.index != nil:
		return reflect.ValueOf(out).FieldByIndex(b.index).Interface()
	}
	v := reflect.New(b.typ).Elem()
	for i, at := range b.fields {
		v.Field(i).Set(reflect.ValueOf(out).FieldByIndex(at))
	}
	return v.Interface()
}

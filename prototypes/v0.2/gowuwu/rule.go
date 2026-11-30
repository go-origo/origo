package gowuwu

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/gowuwu/gowuwu/internal/channel"
)

// Wrap runs a rule around every command here and below, on every channel and in every Call.
// errs are the errors that it can return.
//
// A rule has an input, as a command does, with the same tags, InTransform and validation. A
// field with a header, cookie or flag in any channel's tag never comes from the command's own
// input, so a message or a model can't set it. Each channel reads only its own tag. Without
// one, the field stays empty. The other fields are added to the input of every command below.
func (e *Ext[S]) Wrap[A AnyApp, I any](rule func(c *AppCtx[A, I], next Next) error, errs ...Failure) *S {
	n := e.open()
	r := newRule(n, rule, errs)
	n.rules = append(n.rules, r)
	n.each = append(n.each, func(c *Command) error { c.wrap(r.around(c)); return nil })
	return e.self
}

// Wrap adds a rule to this command only. It is for an Each that chooses the commands, and the
// rule is the same as for an app's Wrap. It runs where that Each is.
func (c *Command) Wrap[A AnyApp, I any](rule func(c *AppCtx[A, I], next Next) error, errs ...Failure) {
	c.open()
	r := newRule(c.node, rule, errs)
	c.addRule(r)
	c.wrap(r.around(c))
}

func newRule[A AnyApp, I any](n *node, rule func(c *AppCtx[A, I], next Next) error, errs []Failure) ruleInfo {
	r := ruleInfo{at: n.core.caller(), in: reflect.TypeFor[I]()}
	if r.in != nothingT {
		var err error
		if r.fields, err = fieldsOf(r.in); err != nil {
			n.fail("%s: %w", r.at, err)
		}
	}
	for _, err := range errs {
		r.errs = append(r.errs, n.declare(err))
	}
	if app := reflect.TypeFor[A](); app != noAppT {
		r.app = app
	}
	r.around = func(c *Command) wrapper {
		return func(call *Call, next Next) error {
			x := &AppCtx[A, I]{call: call}
			if r.fields != nil {
				given, ok := call.Value(inputOf[I]{}).(I)
				if ok {
					x.In = given
				}
				if err := c.ruleInput(call, &x.In, r.fields, ok); err != nil {
					return err
				}
			}
			if r.app != nil {
				bindExt(reflect.ValueOf(&x.ext).Elem(), call)
			}
			return rule(x, next)
		}
	}
	return r
}

// ruleInput reads the input of a rule. A field that the command also has always gets the
// command's value, even after WithInput: a rule must not check one thing while the command
// uses another.
func (c *Command) ruleInput(call *Call, input any, fields []Field, given bool) error {
	shared := func(f Field) int {
		if channel.IsOutside(f.Tag) {
			return -1
		}
		return slices.IndexFunc(c.fields, func(x Field) bool { return x.Name == f.Name })
	}
	if call.req.Read == nil && call.in != nil { // a Call from Go
		from, to := reflect.ValueOf(call.in).Elem(), reflect.ValueOf(input).Elem()
		for _, f := range fields {
			if i := shared(f); i >= 0 {
				to.FieldByIndex(f.index).Set(from.FieldByIndex(c.fields[i].index))
			}
		}
	}
	return decode(call, input, fields, func(name string) (channel.Raw, bool, error) {
		f := fields[slices.IndexFunc(fields, func(f Field) bool { return f.Name == name })]
		switch {
		case given && shared(f) < 0:
		case channel.IsOutside(f.Tag):
			kind, from, ok := channel.Tag(f.Tag, call.outside.String())
			if ok && call.req.Outside != nil {
				v := call.req.Outside(kind, from)
				return channel.Raw{Text: []string{v}}, v != "", nil
			}
		case call.req.Read != nil:
			return call.req.Read(name)
		}
		return channel.Raw{}, false, nil
	})
}

type inputOf[I any] struct{}

// WithInput gives a rule its input, for Call and for tests. A field that the command also has
// still gets the command's value.
func WithInput[I any](ctx context.Context, in I) context.Context {
	return context.WithValue(ctx, inputOf[I]{}, in)
}

type ruleInfo struct {
	at     string
	in     reflect.Type
	app    reflect.Type
	fields []Field
	errs   []*Error
	around func(*Command) wrapper
}

// Outside is a header, cookie or flag that a rule reads from one channel.
type Outside struct {
	Channel    Channel
	Kind, Name string // such as "header" and "Authorization"
	Required   bool
}

// addRule adds what a rule needs to what channels know about the command.
func (c *Command) addRule(r ruleInfo) {
	for _, e := range r.errs {
		c.addError(e)
	}
	if r.app != nil {
		for f := range r.app.Fields() {
			if hasValues(f.Type) && !c.node.core.installed[mixinName(f.Type)] {
				c.node.fail("%s: this rule uses %v, which has %s, but this app doesn't: add it to this app's type", r.at, r.app, shortName(f.Type))
			}
		}
	}
	for _, f := range r.fields {
		if channel.IsOutside(f.Tag) {
			if err := c.addOutside(f); err != nil {
				c.node.fail("%s: %v.%s %w", r.at, r.in, f.Name, err)
			}
			continue
		}
		i := slices.IndexFunc(c.Fields, func(x Field) bool { return norm(x.Name) == norm(f.Name) })
		switch {
		case i < 0:
			c.Fields = append(c.Fields, f)
		case c.Fields[i].Type != f.Type || c.Fields[i].Name != f.Name || source(c.Fields[i]) != source(f):
			c.node.fail("%v: the rule at %s also has %s, but with another type or source: use the same, or rename one", c, r.at, f.Name)
		default:
			c.Fields[i].Required = c.Fields[i].Required || f.Required
		}
	}
}

func (c *Command) addOutside(f Field) error {
	if !f.Textual() {
		return fmt.Errorf("(%v) can't be read from a header, a cookie or a flag: use a simple type", f.Type)
	}
	for id, name := range channel.Names {
		kind, value, ok := channel.Tag(f.Tag, name)
		if !ok {
			continue
		}
		if kind != "header" && kind != "cookie" && kind != "flag" {
			return fmt.Errorf("has a header, a cookie or a flag, so it can't also have %s:%q", name, f.Tag.Get(name))
		}
		o := Outside{Channel(id), kind, value, f.Required}
		i := slices.IndexFunc(c.Outside, func(x Outside) bool {
			return x.Channel == o.Channel && x.Kind == kind && strings.EqualFold(x.Name, value)
		})
		if i < 0 {
			c.Outside = append(c.Outside, o)
		} else {
			c.Outside[i].Required = c.Outside[i].Required || o.Required
		}
	}
	return nil
}

// source is where the tags say that a field comes from.
func source(f Field) (from string) {
	for _, name := range channel.Names {
		if _, _, ok := channel.Tag(f.Tag, name); ok {
			from += fmt.Sprintf("%s:%q ", name, f.Tag.Get(name))
		}
	}
	return from
}

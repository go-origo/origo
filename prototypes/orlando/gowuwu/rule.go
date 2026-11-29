package gowuwu

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// Wrap runs a rule around every command here and below, on every channel and in every Call.
// errs are the errors that it can return.
//
// A rule has an input, as a command does, with the same tags, InTransform and validation. Its
// header and cookie fields come only from the channel, never from the command's own input, so
// a message or a model can't set them. They stay empty if the channel doesn't have them. Its
// other fields are added to the input of every command below.
func (e *Ext[S]) Wrap[A AnyApp, I any](rule func(c *AppCtx[A, I], next Next) error, errs ...Failure) *S {
	n := e.open()
	info := ruleInfo{at: n.core.caller(), in: reflect.TypeFor[I]()}
	if info.in != nothingT {
		var err error
		if info.fields, err = fieldsOf(info.in); err != nil {
			n.fail("%s: %w", info.at, err)
		}
	}
	for _, err := range errs {
		info.errs = append(info.errs, n.declare(err))
	}
	if app := reflect.TypeFor[A](); app != noAppT {
		info.app = app
	}
	n.rules = append(n.rules, info)
	n.each = append(n.each, func(c *Command) error {
		c.wrap(func(call *Call, next Next) error {
			x := &AppCtx[A, I]{call: call}
			if info.fields != nil {
				given, ok := call.Value(inputOf[I]{}).(I)
				if ok {
					x.In = given
				}
				if err := c.ruleInput(call, &x.In, info.fields, ok); err != nil {
					return err
				}
			}
			if info.app != nil {
				bindExt(reflect.ValueOf(&x.ext).Elem(), call)
			}
			return rule(x, next)
		})
		return nil
	})
	return e.self
}

// ruleInput reads the input of a rule. A field that the command also has always gets the
// command's value, even after WithInput: a rule must not check one thing while the command
// uses another.
func (c *Command) ruleInput(call *Call, input any, fields []Field, given bool) error {
	shared := func(f Field) int {
		if _, outside := f.outside(); outside {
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
	return decode(call, input, fields, func(f Field) (Raw, bool, error) {
		if given && shared(f) < 0 {
			return Raw{}, false, nil
		}
		return call.req.readRule(f)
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
}

// Outside is a header or a cookie that a rule reads.
type Outside struct {
	From, Name string // From is "header" or "cookie"
	Required   bool
}

func (f Field) outside() (Outside, bool) {
	for _, from := range []string{"header", "cookie"} {
		if name, ok := f.Tag.Lookup(from); ok {
			if name == "" {
				name = f.Name
			}
			return Outside{from, name, f.Required}, true
		}
	}
	return Outside{}, false
}

func (r Request) readRule(f Field) (Raw, bool, error) {
	if o, ok := f.outside(); ok {
		read := r.Header
		if o.From == "cookie" {
			read = r.Cookie
		}
		if read == nil {
			return Raw{}, false, nil
		}
		v := read(o.Name)
		return Raw{Text: []string{v}}, v != "", nil
	}
	if r.Read == nil {
		return Raw{}, false, nil
	}
	return r.Read(f)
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
		if o, ok := f.outside(); ok {
			if !f.Textual() {
				c.node.fail("%s: %v.%s (%v) can't be read from a %s: use a simple type", r.at, r.in, f.Name, f.Type, o.From)
			}
			i := slices.IndexFunc(c.Outside, func(x Outside) bool { return x.From == o.From && strings.EqualFold(x.Name, o.Name) })
			if i < 0 {
				c.Outside = append(c.Outside, o)
			} else {
				c.Outside[i].Required = c.Outside[i].Required || o.Required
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

// source is the tag that says where a field comes from.
func source(f Field) string {
	for _, from := range []string{"path", "query", "header", "cookie", "body"} {
		if name, ok := f.Tag.Lookup(from); ok {
			return fmt.Sprintf("%s %q", from, name)
		}
	}
	return ""
}

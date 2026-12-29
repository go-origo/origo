package core

import (
	"context"
	"encoding"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/go-origo/origo/internal/channel"
)

// View describes the inputs and errors visible to one channel.
type View struct {
	Fields         []Field
	Outside        []Outside
	Errors         []*Error
	ext            []resolverKey
	slots          map[*resolver]int
	singleResolver *resolver
	errMap         map[reflect.Type]*Error
	singleErrType  reflect.Type
	singleErr      *Error
	mws            []*middleware
	befores        [][]*middleware // Indexed by the next wrapper, or len(mws) before the command.
	nexts          []Next
	copies         map[reflect.Type][]fieldCopy
	running        Running
	directBodyOK   bool
}

// UsesExt reports whether a resolver is used by this view.
func (v View) UsesExt(name string, t reflect.Type) bool {
	return slices.Contains(v.ext, resolverKey{name, t})
}

// Info describes a registered command.
type Info struct {
	At  string
	Doc Doc
	// Func names the registered Go function, such as "example.com/app/todos.Service.Create",
	// for tools that show it. It is empty for a function literal, whose name the compiler
	// numbers and changes when another one is added before it.
	Func    string
	In, Out reflect.Type
	// Stream is true for a stream command, whose Out is the type of each item.
	Stream     bool
	viewArr    [8]*View
	extraViews map[string]*View
	n          *node
	s          *shared
	input      *inputPlan
	output     *Output
	failed     []Failure
	inPool     atomic.Pointer[sync.Pool]
	execAny    func(context.Context, source, *call) (any, error)
	execAnyPtr func(context.Context, source, *call) (any, error)
	runAny     func(*runCtx, source, *View) (any, error)
	rawHTTP    http.Handler
	eventNames []string
	callJSON   func(context.Context, []byte, func(any) error, func(string) error) (any, error)
}

// CallJSON runs the command as Call does (Before hooks, middleware, resolvers
// and validation of the Call view), with the input decoded from a JSON object
// that may name only its fields; empty data is the zero input. A stream command
// sends each item to item, which must be set for one; its result is nil. A
// non-nil confirm runs where a channel's Request.Confirm does, with the prompt
// the input's CLIConfirm method gives, if any. It is for tools such as the
// command:call built-in, never a hot path.
func (c *Info) CallJSON(_ channel.Key, ctx context.Context, data []byte, item func(any) error, confirm func(prompt string) error) (any, error) {
	switch {
	case c == nil:
		return nil, errors.New("origo: CallJSON on a nil command")
	case c.rawHTTP != nil:
		return nil, fmt.Errorf("origo: %s: a raw handler has no input to call it with", c.At)
	case c.callJSON == nil:
		return nil, fmt.Errorf("origo: %s: CallJSON on a command that was never registered", c.At)
	case c.Stream && item == nil:
		return nil, fmt.Errorf("origo: %s: a stream command needs an item function", c.At)
	}
	// The local assignment preserves the interface identity on Go 1.27.4.
	out, err := c.callJSON(ctx, data, item, confirm)
	return out, err
}

// funcName returns the stable name of a function value, or "" for a function literal.
// A method value loses its "-fm" suffix and pointer receiver, and a generic function its
// type arguments, so the name reads as it is written in the source.
func funcName(v reflect.Value) string {
	if v.Kind() != reflect.Func || v.IsNil() {
		return ""
	}
	f := runtime.FuncForPC(v.Pointer())
	if f == nil {
		return ""
	}
	name := stripTypeArgs(strings.TrimSuffix(f.Name(), "-fm"))
	name = strings.NewReplacer("(*", "", ")", "").Replace(name)
	last := name[strings.LastIndex(name, "/")+1:]
	for part := range strings.SplitSeq(last, ".") {
		if isLiteralPart(part) {
			return ""
		}
	}
	return name
}

// stripTypeArgs removes each bracketed group of type arguments, so that
// "pkg.(*Svc[...]).Do[...]" keeps its method: "pkg.(*Svc).Do".
func stripTypeArgs(name string) string {
	var b strings.Builder
	depth := 0
	for _, r := range name {
		switch {
		case r == '[':
			depth++
		case r == ']' && depth > 0:
			depth--
		case depth == 0:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// isLiteralPart reports whether part is a compiler-made name such as "func2" or "gowrap1".
func isLiteralPart(part string) bool {
	for _, prefix := range []string{"func", "gowrap", "deferwrap"} {
		if rest, ok := strings.CutPrefix(part, prefix); ok && rest != "" && strings.Trim(rest, "0123456789") == "" {
			return true
		}
	}
	return false
}

// Events returns the names of events this command listens to via ON or queue.When.
func (c *Info) Events() []string {
	return slices.Clone(c.eventNames)
}

func (c *Info) viewPtr(ch string) (*View, bool) {
	if i := channelIndex(ch); i >= 0 {
		v := c.viewArr[i]
		return v, v != nil
	}
	v := c.extraViews[ch]
	return v, v != nil
}

func (c *Info) setView(ch string, v *View) {
	if i := channelIndex(ch); i >= 0 {
		c.viewArr[i] = v
		return
	}
	if c.extraViews == nil {
		c.extraViews = map[string]*View{}
	}
	c.extraViews[ch] = v
}

// For returns a copy of the view for a channel. An empty name selects Call.
func (c *Info) For(ch string) (View, bool) {
	vp, ok := c.viewPtr(ch)
	if !ok {
		return View{}, false
	}
	v := *vp
	v.Fields = slices.Clone(v.Fields)
	v.Outside = slices.Clone(v.Outside)
	v.Errors = slices.Clone(v.Errors)
	for i, e := range v.Errors {
		copy := *e
		v.Errors[i] = &copy
	}
	v.ext = slices.Clone(v.ext)
	return v, true
}

// Views yields the base view followed by each exposed channel view.
func (c *Info) Views() iter.Seq2[string, View] {
	return func(yield func(string, View) bool) {
		if v, ok := c.For(""); ok && !yield("", v) {
			return
		}
		for _, ch := range channel.Names {
			if v, ok := c.For(ch); ok && !yield(ch, v) {
				return
			}
		}
	}
}

// CheckZeroInput checks builtin validation on input fields a channel leaves
// unset. It skips plans with InTransform and never invokes user callbacks.
func (c *Info) CheckZeroInput(_ channel.Key, ch string) error {
	v, ok := c.viewPtr(ch)
	if !ok {
		return nil
	}
	var errs []error
	check := func(p *inputPlan) {
		if p.hasInTransform {
			return
		}
		state := validationState{zeroInput: p}
		p.channel(ch).check(reflect.Zero(p.typ), &state)
		if len(state.bad) != 0 {
			errs = append(errs, fmt.Errorf("%v: %w", p.typ, validationErrors(c, state.bad...)))
		}
	}
	for _, mw := range v.mws {
		check(mw.input)
	}
	for _, group := range v.befores {
		for _, hook := range group {
			check(hook.input)
		}
	}
	for _, key := range v.ext {
		if r := c.s.resolvers[key]; !r.late {
			check(r.input)
		}
	}
	check(c.input)
	return errors.Join(errs...)
}

// CheckInput checks the validation rules of ch on in, a value of type c.In, custom
// rules included, before a channel stores it to run later. It runs neither InTransform
// nor Validate, and skips an input with InTransform, which may fix it.
func (c *Info) CheckInput(_ channel.Key, ch string, in any) error {
	v := reflect.ValueOf(in)
	if !v.IsValid() || v.Type() != c.In {
		return fmt.Errorf("origo: %s: the input is %T, not %v", c.At, in, c.In)
	}
	if c.input == nil || c.input.hasInTransform {
		return nil
	}
	return c.input.channel(ch).validate(v, c)
}

// ReadsJSON reports whether the command's own input, not only its middleware's, has
// the JSON field name.
func (c *Info) ReadsJSON(name string) bool {
	return c.input != nil && slices.ContainsFunc(c.input.fields, func(f Field) bool { return f.Name == name })
}

// EncodeInput returns the JSON object from which JSONRequest reads in, a value of type
// c.In, on ch. Each field is encoded as its reader decodes it, by its type alone, and
// equal inputs give equal JSON. Absent and zero fields are left out, down to nested
// ones, so a core.Sometimes stays absent. A set field that ch does not read fails, and
// so does a sent core.Sometimes that omitempty would leave out.
func (c *Info) EncodeInput(_ channel.Key, ch string, in any) ([]byte, error) {
	v := reflect.ValueOf(in)
	if !v.IsValid() || v.Type() != c.In {
		return nil, fmt.Errorf("origo: %s: the input is %T, not %v", c.At, in, c.In)
	}
	out := map[string]jsontext.Value{}
	if c.input == nil {
		return []byte("{}"), nil
	}
	for i := range c.input.fields {
		f := &c.input.fields[i]
		fv := v.FieldByIndex(f.index)
		if f.isExt || !f.Normal(ch) {
			if !fv.IsZero() {
				return nil, fmt.Errorf("origo: %s: %s does not read the input field %s, which is set", c.At, ch, c.In.FieldByIndex(f.index).Name)
			}
			continue
		}
		if f.Sometimes() && !fv.Field(sometimesPresent).Bool() || fv.IsZero() && !f.Required {
			continue
		}
		data, err := channel.MarshalJSON(fv.Interface(), json.Deterministic(true), json.OmitZeroStructFields(true))
		if err != nil {
			return nil, fmt.Errorf("origo: %s: the input field %q can't be encoded: %w", c.At, f.Name, err)
		}
		// After the marshal, which fails on a cycle.
		if name := omittedSometimes(fv); name != "" {
			return nil, fmt.Errorf("origo: %s: the input field %q can't be encoded: omitempty leaves out the sent value of %s, use omitzero", c.At, f.Name, name)
		}
		out[f.Name] = data
	}
	return channel.MarshalJSON(out, json.Deterministic(true))
}

// omittedSometimes returns the name of a sent core.Sometimes inside v that omitempty
// drops, such as Some(""), which would be read back as absent.
func omittedSometimes(v reflect.Value) string {
	if _, ok := SometimesElem(v.Type()); ok {
		if !v.Field(sometimesPresent).Bool() {
			return ""
		}
		return omittedSometimes(v.Field(sometimesValue))
	}
	// A custom encoder owns its representation and may hide a cyclic field.
	if v.Type().Name() != "" {
		ptr := reflect.PointerTo(v.Type())
		if ptr.Implements(reflect.TypeFor[encoding.TextMarshaler]()) || slices.ContainsFunc(jsonWriters, ptr.Implements) {
			return ""
		}
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			return omittedSometimes(v.Elem())
		}
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return ""
		}
		for i := range v.Len() {
			if name := omittedSometimes(v.Index(i)); name != "" {
				return name
			}
		}
	case reflect.Map:
		for it := v.MapRange(); it.Next(); {
			if name := omittedSometimes(it.Value()); name != "" {
				return name
			}
		}
	case reflect.Struct:
		for i := range v.NumField() {
			sf := v.Type().Field(i)
			name, opts, _ := strings.Cut(sf.Tag.Get("json"), ",")
			if !sf.IsExported() && !sf.Anonymous || name == "-" {
				continue
			}
			fv := v.Field(i)
			if _, ok := SometimesElem(sf.Type); ok && fv.Field(sometimesPresent).Bool() && slices.Contains(strings.Split(opts, ","), "omitempty") {
				data, err := channel.MarshalJSON(fv.Interface(), json.OmitZeroStructFields(true))
				if s := string(data); err == nil && (s == `""` || s == "null" || s == "{}" || s == "[]") {
					return sf.Name
				}
			}
			if nested := omittedSometimes(fv); nested != "" {
				return nested
			}
		}
	}
	return ""
}

// DecodeInput returns the c.In that EncodeInput encoded, without the fields that
// resolvers fill.
func (c *Info) DecodeInput(_ channel.Key, data []byte) (any, error) {
	v := reflect.New(c.In).Elem()
	var values map[string]jsontext.Value
	if err := channel.UnmarshalJSON(data, &values); err != nil {
		return nil, fmt.Errorf("origo: %s: %w", c.At, err)
	}
	if c.input == nil {
		return v.Interface(), nil
	}
	for i := range c.input.fields {
		f := &c.input.fields[i]
		value, ok := values[f.Name]
		if !ok || f.isExt || f.Name == "" {
			continue
		}
		if err := channel.UnmarshalJSON(value, v.FieldByIndex(f.index).Addr().Interface()); err != nil {
			return nil, fmt.Errorf("origo: %s: %q: %w", c.At, f.Name, err)
		}
	}
	return v.Interface(), nil
}

// UsesExt reports whether the base view uses the given resolver.
func (c *Info) UsesExt(name string, t reflect.Type) bool {
	v, ok := c.viewPtr("")
	return ok && v.UsesExt(name, t)
}

// Value retrieves metadata from the command or its nearest enclosing branch.
func (c *Info) Value(key any) (any, bool) {
	if key == nil || !reflect.ValueOf(key).Comparable() {
		return nil, false
	}
	for n := c.n; n != nil; n = n.parent {
		if v, ok := n.meta[key]; ok {
			return v, true
		}
	}
	return nil, false
}

// Outside describes a value supplied as a header, cookie or flag.
type Outside struct {
	Channel, Kind, Name string
	Field               Field
}

// RawHTTPHandler returns the raw net/http handler registered with Handler, or nil.
func (c *Info) RawHTTPHandler(_ channel.Key) http.Handler {
	if c == nil {
		return nil
	}
	return c.rawHTTP
}

// Method returns the method for an HTTP command.
func (c *Info) Method(ch string) string {
	if ch != "http" {
		return ""
	}
	method, _, _ := strings.Cut(c.n.address[ch], " ")
	return method
}

// Address returns the command address, including any branch prefixes.
func (c *Info) Address(ch string) string {
	own, ok := c.n.address[ch]
	if !ok {
		return ""
	}
	if ch == "http" {
		_, own, _ = strings.Cut(own, " ")
	}
	if own == "" || c.n.parent == nil {
		return own
	}
	parts := []string{own}
	for n := c.n.parent; n != nil; n = n.parent {
		if a := n.address[ch]; a != "" {
			parts = append(parts, a)
		}
	}
	slices.Reverse(parts)
	return strings.Join(parts, joins[ch])
}

// String identifies a command by an address or by its registration location.
func (c *Info) String() string {
	for _, ch := range channel.Names {
		if a := c.Address(ch); a != "" {
			return strings.TrimSpace(c.Method(ch) + " " + a)
		}
	}
	return c.At
}

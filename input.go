package gowuwu

import (
	"bytes"
	"context"
	"encoding"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gowuwu/gowuwu/internal/channel"
)

// cache keeps what is read from a type. Build fills it, so calls only use it.
type cache[V any] struct{ m sync.Map }

func (c *cache[V]) get(t reflect.Type, read func(reflect.Type) V) V {
	if v, ok := c.m.Load(t); ok {
		return v.(V)
	}
	v, _ := c.m.LoadOrStore(t, read(t))
	return v.(V)
}

// Field is a field of an input. It says where it comes from:
//
//	json:"title"                a normal value, with this name on every channel
//	http:"header=X", cli, mcp   only what these channels say, if there is no json
//	ext:"auth"                  a resolver, never a client
type Field struct {
	Name     string // "" without json
	Type     reflect.Type
	Tag      reflect.StructTag
	Required bool
	ext      string
	isExt    bool
	rules    []rule
	index    []int
}

type rule struct{ name, arg string }

type inputType struct {
	fields []Field
	err    error
}

var inputTypes cache[*inputType]

func inputInfo(t reflect.Type) *inputType { return inputTypes.get(t, readInputType) }

func readInputType(t reflect.Type) *inputType {
	in := &inputType{}
	if t.Kind() != reflect.Struct {
		in.err = fmt.Errorf("the input %v must be a struct", t)
		return in
	}
	in.read(t, t, nil)
	seen := map[string]string{}
	for _, f := range in.fields {
		if key := strings.ToLower(f.Name); f.Name != "" {
			if seen[key] != "" {
				in.fail("%v has two fields called %q", t, f.Name)
			}
			seen[key] = f.Name
		}
	}
	return in
}

func (in *inputType) fail(format string, args ...any) {
	in.err = errors.Join(in.err, fmt.Errorf(format, args...))
}

func (in *inputType) read(top, t reflect.Type, at []int) {
	for sf := range t.Fields() {
		index := append(append([]int{}, at...), sf.Index...)
		ext, isExt := sf.Tag.Lookup("ext")
		name, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
		tagged := channel.Tagged(sf.Tag)
		f := Field{Name: name, Type: sf.Type, Tag: sf.Tag, ext: ext, isExt: isExt, index: index}
		if err := channel.Check(sf.Tag, channel.Input); err != nil {
			in.fail("%v.%s: %w", top, sf.Name, err)
			continue
		}
		switch {
		case sf.Anonymous && !isExt && name == "" && !tagged:
			if sf.Type.Kind() != reflect.Struct {
				in.fail("%v.%s: only a struct can be embedded in an input", top, sf.Name)
			} else {
				in.read(top, sf.Type, index)
			}
			continue
		case !sf.IsExported():
			if isExt || name != "" || tagged {
				in.fail("%v.%s has a tag, so it must be exported", top, sf.Name)
			}
			continue
		case isExt && (ext == "" || tagged || sf.Tag.Get("json") != ""):
			in.fail("%v.%s: ext needs a name, and can't be beside json or the tag of a channel", top, sf.Name)
			continue
		case isExt:
			in.fields = append(in.fields, f)
			continue
		case name == "-" && !tagged: // the input's own methods can use it
			continue
		case name == "-" || name == "" && !tagged:
			in.fail("%v.%s must say where it comes from: add json, the tag of a channel or ext", top, sf.Name)
			continue
		case name == "" && !channel.IsOutside(sf.Tag):
			in.fail("%v.%s needs json too: it is its name on the other channels", top, sf.Name)
			continue
		case channel.IsOutside(sf.Tag) && !f.Textual():
			in.fail("%v.%s (%v) can't come from a header, a cookie or a flag: use a simple type", top, sf.Name, sf.Type)
			continue
		}
		if rules := sf.Tag.Get("validate"); rules != "" {
			for r := range strings.SplitSeq(rules, ",") {
				key, arg, _ := strings.Cut(r, "=")
				f.rules = append(f.rules, rule{key, arg})
				f.Required = f.Required || key == "required"
			}
		}
		in.fields = append(in.fields, f)
	}
}

// nested checks what is inside the fields: JSON fills it, so a value that only a resolver can
// give must not be there.
func (s *shared) nested(top, t reflect.Type, seen map[reflect.Type]bool) error {
	if seen[t] {
		return nil
	}
	seen[t] = true
	if err := s.onlyResolver(top, t); err != nil {
		return err
	}
	switch t.Kind() {
	case reflect.Map:
		return errors.Join(s.nested(top, t.Key(), seen), s.nested(top, t.Elem(), seen))
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return s.nested(top, t.Elem(), seen)
	case reflect.Struct:
		if reads(t) {
			return nil
		}
	default:
		return nil
	}
	for f := range t.Fields() {
		if err := channel.Check(f.Tag, channel.Input); err != nil {
			return wrapField(t, f, err)
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		_, isExt := f.Tag.Lookup("ext")
		switch {
		case isExt:
			return fmt.Errorf("%v.%s: ext works only on the fields of an input, not inside them", t, f.Name)
		case !f.IsExported() && !f.Anonymous || name == "-":
			continue
		case name == "" && !f.Anonymous:
			return fmt.Errorf("%v.%s, inside %v, needs json", t, f.Name, top)
		}
		if err := s.nested(top, f.Type, seen); err != nil {
			return err
		}
	}
	return nil
}

func (s *shared) onlyResolver(top, t reflect.Type) error {
	for _, r := range s.resolverList {
		if r.key.t == t {
			return fmt.Errorf("%v has a %v from the client, but only a resolver can give it: add ext:%q", top, t, r.key.ext)
		}
	}
	return nil
}

var (
	textUnmarshalerT = reflect.TypeFor[encoding.TextUnmarshaler]()
	jsonReaders      = []reflect.Type{textUnmarshalerT, reflect.TypeFor[json.Unmarshaler](), reflect.TypeFor[json.UnmarshalerFrom]()}
	timeT            = reflect.TypeFor[time.Time]()
	durationT        = reflect.TypeFor[time.Duration]()
)

// reads reports whether t reads its own JSON or text.
func reads(t reflect.Type) bool {
	for _, i := range jsonReaders {
		if t.Implements(i) || reflect.PointerTo(t).Implements(i) {
			return true
		}
	}
	return false
}

// Textual reports whether the field can be written as plain text.
func (f Field) Textual() bool { return textual(f.Type) }

func textual(t reflect.Type) bool {
	return textType(t, nil, false)
}

func textType(t reflect.Type, path []reflect.Type, element bool) bool {
	if slices.Contains(path, t) {
		return false
	}
	if reflect.PointerTo(t).Implements(textUnmarshalerT) {
		return true
	}
	switch t.Kind() {
	case reflect.Pointer:
		return textType(t.Elem(), append(path, t), element)
	case reflect.Slice:
		return !element && textType(t.Elem(), append(path, t), true)
	case reflect.Uint8:
		return !element
	}
	return t.Kind() == reflect.String || t.Kind() >= reflect.Bool && t.Kind() <= reflect.Float64
}

// ---- reading

// source is where a call reads from: a channel, or the input given to Call.
type source struct {
	channel string
	req     channel.Request
	own     reflect.Value // only in Call
}

// inputPlan holds the input metadata and resolver bindings checked by Build.
// The same plan drives view aggregation and runtime filling.
type inputPlan struct {
	fields    []Field
	resolvers []inputResolver
}

type inputResolver struct {
	field    Field
	resolver *resolver
}

func (s *shared) compileInput(t reflect.Type, own bool) (*inputPlan, error) {
	info := inputInfo(t)
	p := &inputPlan{fields: info.fields}
	errs := []error{info.err}
	for _, f := range p.fields {
		if f.isExt {
			key := resolverKey{f.ext, f.Type}
			if r := s.resolvers[key]; r != nil {
				p.resolvers = append(p.resolvers, inputResolver{f, r})
			} else {
				errs = append(errs, fmt.Errorf("%v: no resolver gives ext:%q of type %v", t, f.ext, f.Type))
			}
			continue
		}
		errs = append(errs, s.nested(t, f.Type, map[reflect.Type]bool{}), s.checkRules(t, f))
		if !own && f.Name != "" && channel.IsOutside(f.Tag) {
			errs = append(errs, fmt.Errorf("%v.%s: a middleware or resolver header, cookie or flag cannot also have json", t, f.Name))
		}
	}
	return p, errors.Join(errs...)
}

// fill resolves dependencies before reading client fields. It restores them
// after InTransform so trusted values survive both decoding and transformation.
func (c *call) fill(ctx context.Context, in any, plan *inputPlan) error {
	v := reflect.ValueOf(in).Elem()
	for _, binding := range plan.resolvers {
		if _, err := c.resolve(ctx, binding.resolver); err != nil {
			return err
		}
	}
	if err := c.src.decode(ctx, v, plan.fields); err != nil {
		return err
	}
	if err := c.writeResolved(ctx, v, plan.resolvers); err != nil {
		return err
	}
	if transform, ok := in.(interface{ InTransform(context.Context) error }); ok {
		if err := transform.InTransform(ctx); err != nil {
			return err
		}
		if err := c.writeResolved(ctx, v, plan.resolvers); err != nil {
			return err
		}
	}
	return plan.validate(c.s, c.src.channel, v)
}

func (c *call) writeResolved(ctx context.Context, v reflect.Value, bindings []inputResolver) error {
	for _, binding := range bindings {
		value, err := c.resolve(ctx, binding.resolver)
		if err != nil {
			return err
		}
		v.FieldByIndex(binding.field.index).Set(value)
	}
	return nil
}

func outsideKind(kind string) bool {
	return kind == "header" || kind == "cookie" || kind == "flag"
}

// decode reads every field except the ones with ext.
func (src *source) decode(ctx context.Context, in reflect.Value, fields []Field) error {
	if src.own.IsValid() {
		return src.fromCall(ctx, in, fields)
	}
	var bad []FieldError
	for _, f := range fields {
		if f.isExt {
			continue
		}
		var raw channel.Raw
		var ok bool
		var err error
		kind, name, tagged := channel.Tag(f.Tag, src.channel)
		switch {
		case tagged && outsideKind(kind):
			if src.req.Outside != nil {
				raw.Text, ok = src.req.Outside(kind, name)
			}
		case f.Name != "" && src.req.Read != nil:
			raw, ok, err = src.req.Read(f.Name)
		}
		if err != nil {
			if bad, ok := errors.AsType[*Error](err); ok && bad != nil && bad.builtin {
				return err
			}
			return &readError{err}
		}
		if ok && set(in.FieldByIndex(f.index), raw) != nil {
			bad = append(bad, FieldError{f.shown(src.channel), "must be " + describe(f.Type)})
		}
	}
	return ValidationErrors(bad...)
}

// fromCall copies the input of Call. A middleware or a resolver gets the one of WithInput,
// but a field that the command has too always has the same value.
func (src *source) fromCall(ctx context.Context, in reflect.Value, fields []Field) error {
	if in.Type() == src.own.Type() {
		in.Set(src.own)
		return nil
	}
	given, _ := ctx.Value(givenKey{}).(*givenInput)
	for g := given; g != nil; g = g.parent {
		if g.value.Type() == in.Type() {
			in.Set(g.value)
			break
		}
	}
	for _, f := range fields {
		for _, o := range inputInfo(src.own.Type()).fields {
			if f.Name != "" && f.Name == o.Name {
				in.FieldByIndex(f.index).Set(src.own.FieldByIndex(o.index))
			}
		}
	}
	return nil
}

type givenKey struct{}

type givenInput struct {
	value  reflect.Value
	parent *givenInput
}

// WithInput supplies middleware or resolver input for the next Call.
func WithInput[I any](ctx context.Context, in I) context.Context {
	parent, _ := ctx.Value(givenKey{}).(*givenInput)
	return context.WithValue(ctx, givenKey{}, &givenInput{value: reflect.ValueOf(&in).Elem(), parent: parent})
}

// shown is the name that the client knows, such as a header's.
func (f Field) shown(ch string) string {
	if _, name, ok := channel.Tag(f.Tag, ch); ok && name != "" {
		return name
	}
	return f.Name
}

func set(v reflect.Value, raw channel.Raw) error {
	if raw.JSON != nil {
		return channel.UnmarshalJSON(raw.JSON, v.Addr().Interface(), json.RejectUnknownMembers(true))
	}
	if len(raw.Text) == 0 {
		return errors.New("no value")
	}
	if u, ok := v.Addr().Interface().(encoding.TextUnmarshaler); ok {
		return u.UnmarshalText([]byte(raw.Text[0]))
	}
	s := raw.Text[0]
	var err error
	switch {
	case v.Kind() == reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), len(raw.Text), len(raw.Text)))
		for i, s := range raw.Text {
			err = errors.Join(err, set(v.Index(i), channel.Raw{Text: []string{s}}))
		}
	case v.Kind() == reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		err = set(v.Elem(), raw)
	case v.Type() == durationT:
		var d time.Duration
		d, err = time.ParseDuration(s)
		v.SetInt(int64(d))
	case v.Kind() == reflect.String:
		v.SetString(s)
	case v.Kind() == reflect.Bool:
		var b bool
		b, err = strconv.ParseBool(s)
		v.SetBool(b)
	case v.CanInt():
		var n int64
		n, err = strconv.ParseInt(s, 10, v.Type().Bits())
		v.SetInt(n)
	case v.CanUint():
		var n uint64
		n, err = strconv.ParseUint(s, 10, v.Type().Bits())
		v.SetUint(n)
	case v.CanFloat():
		var n float64
		n, err = strconv.ParseFloat(s, v.Type().Bits())
		v.SetFloat(n)
	default:
		return fmt.Errorf("%v cannot be read from text", v.Type())
	}
	return err
}

func describe(t reflect.Type) string {
	switch k := t.Kind(); {
	case k == reflect.Pointer:
		return describe(t.Elem())
	case reads(t):
		return "a valid value"
	case k == reflect.Bool:
		return "true or false"
	case k == reflect.String:
		return "text"
	case k >= reflect.Int && k <= reflect.Uintptr:
		return "a whole number in range"
	case k == reflect.Float32 || k == reflect.Float64:
		return "a number"
	case k == reflect.Slice:
		return "a list"
	}
	return "a valid value"
}

// ReadJSON reads a JSON object with only these fields. Channels use it.
func ReadJSON(_ channel.Key, data []byte, fields []Field) (func(field string) (channel.Raw, bool, error), error) {
	var all map[string]jsontext.Value
	if data = bytes.TrimSpace(data); len(data) > 0 {
		if data[0] != '{' || channel.UnmarshalJSON(data, &all) != nil {
			return nil, ChannelError(channel.Key{}, CategoryInvalid, "invalid_input", "the input must be a valid JSON object")
		}
	}
	var bad []FieldError
	for key := range all {
		if !slices.ContainsFunc(fields, func(f Field) bool { return f.Name == key }) {
			bad = append(bad, FieldError{key, "is not a known field"})
		}
	}
	if len(bad) != 0 {
		slices.SortFunc(bad, func(a, b FieldError) int { return strings.Compare(a.Field, b.Field) })
		return nil, ValidationErrors(bad...)
	}
	return func(field string) (channel.Raw, bool, error) {
		v, ok := all[field]
		return channel.Raw{JSON: v}, ok, nil
	}, nil
}

// Normal reports whether this channel reads the field as a normal value, with its json name.
func (f Field) Normal(ch string) bool {
	kind, _, _ := channel.Tag(f.Tag, ch)
	return f.Name != "" && kind != "header" && kind != "cookie" && kind != "flag"
}

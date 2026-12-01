package gowuwu

import (
	"context"
	"encoding"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
		if err := s.onlyResolver(top, t); err != nil {
			return err
		}
		if t.Kind() == reflect.Map {
			if err := s.nested(top, t.Key(), seen); err != nil {
				return err
			}
		}
		t = t.Elem()
	}
	if err := s.onlyResolver(top, t); err != nil {
		return err
	}
	if t.Kind() != reflect.Struct || seen[t] || reads(t) {
		return nil
	}
	seen[t] = true
	for f := range t.Fields() {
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
	for k := range s.resolvers {
		if k.t == t {
			return fmt.Errorf("%v has a %v from the client, but only a resolver can give it: add ext:%q", top, t, k.ext)
		}
	}
	return nil
}

var (
	textUnmarshalerT = reflect.TypeFor[encoding.TextUnmarshaler]()
	jsonReaders      = []reflect.Type{textUnmarshalerT, reflect.TypeFor[json.Unmarshaler](), reflect.TypeFor[json.UnmarshalerFrom]()}
	timeT            = reflect.TypeFor[time.Time]()
)

// reads reports whether t reads its own JSON or text.
func reads(t reflect.Type) bool {
	for _, i := range jsonReaders {
		if reflect.PointerTo(t).Implements(i) {
			return true
		}
	}
	return false
}

// Textual reports whether the field can be written as plain text.
func (f Field) Textual() bool { return textual(f.Type) }

func textual(t reflect.Type) bool {
	if reflect.PointerTo(t).Implements(textUnmarshalerT) {
		return true
	}
	switch t.Kind() {
	case reflect.Pointer:
		return textual(t.Elem())
	case reflect.Slice:
		return t.Elem().Kind() != reflect.Slice && t.Elem().Kind() != reflect.Uint8 && textual(t.Elem())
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
		case tagged && (kind == "header" || kind == "cookie" || kind == "flag"):
			raw.Text, ok = src.req.Outside(kind, name)
		case f.Name != "":
			raw, ok, err = src.req.Read(f.Name)
		}
		if err != nil {
			if bad, ok := errors.AsType[*Error](err); ok && bad.builtin {
				return err
			}
			return &readError{err}
		}
		if ok && set(in.FieldByIndex(f.index), raw) != nil {
			bad = append(bad, FieldError{f.shown(src.channel), "must be " + describe(f.Type)})
		}
	}
	if bad != nil {
		return badInput(bad...)
	}
	return nil
}

// fromCall copies the input of Call. A middleware or a resolver gets the one of WithInput,
// but a field that the command has too always has the same value.
func (src *source) fromCall(ctx context.Context, in reflect.Value, fields []Field) error {
	if in.Type() == src.own.Type() {
		in.Set(src.own)
		return nil
	}
	if given := ctx.Value(givenKey{in.Type()}); given != nil {
		in.Set(reflect.ValueOf(given))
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

type givenKey struct{ t reflect.Type }

// WithInput gives a middleware or a resolver its input, for Call.
func WithInput[I any](ctx context.Context, in I) context.Context {
	return context.WithValue(ctx, givenKey{reflect.TypeFor[I]()}, in)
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
		return json.Unmarshal(raw.JSON, v.Addr().Interface(), json.RejectUnknownMembers(true))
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
	if len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &all); err != nil {
			e := badInput()
			e.Message = "the input must be a valid JSON object"
			return nil, e
		}
	}
	var bad []FieldError
next:
	for key := range all {
		for _, f := range fields {
			if f.Name == key {
				continue next
			}
		}
		bad = append(bad, FieldError{key, "is not a known field"})
	}
	if bad != nil {
		return nil, badInput(bad...)
	}
	return func(field string) (channel.Raw, bool, error) {
		v, ok := all[field]
		return channel.Raw{JSON: v}, ok, nil
	}, nil
}

// ---- preparing and checking

func prepare(ctx context.Context, in any) error {
	if t, ok := in.(interface{ InTransform(context.Context) error }); ok {
		return t.InTransform(ctx)
	}
	return nil
}

func (s *shared) validate(ch string, in any, fields []Field) error {
	var bad []FieldError
	v := reflect.ValueOf(in).Elem()
	for _, f := range fields {
		if msg := s.check(f, v.FieldByIndex(f.index)); msg != "" {
			bad = append(bad, FieldError{f.shown(ch), msg})
		}
	}
	if bad != nil {
		return badInput(bad...)
	}
	return nil
}

// customRule is made by Rule.
type customRule struct {
	t     reflect.Type
	check func(v any, arg string) error
}

func (s *shared) check(f Field, v reflect.Value) string {
	for _, r := range f.rules {
		switch r.name {
		case "required":
			if v.IsZero() {
				return "is required"
			}
		case "omitempty":
			if v.IsZero() {
				return ""
			}
		case "min", "max":
			n, unit := size(v)
			limit, _ := strconv.ParseFloat(r.arg, 64)
			if r.name == "min" && n < limit {
				return "must be at least " + r.arg + unit
			}
			if r.name == "max" && n > limit {
				return "must be at most " + r.arg + unit
			}
		default:
			if err := s.rules[r.name].check(v.Interface(), r.arg); err != nil {
				return err.Error()
			}
		}
	}
	return ""
}

// sized is the kind of limit of min and max: "" if t can't have one.
func sized(t reflect.Type) string {
	switch k := t.Kind(); {
	case k == reflect.String:
		return "length"
	case k == reflect.Slice:
		return "items"
	case k >= reflect.Int && k <= reflect.Uintptr || k == reflect.Float32 || k == reflect.Float64:
		return "number"
	}
	return ""
}

func size(v reflect.Value) (n float64, unit string) {
	switch {
	case v.Kind() == reflect.String:
		return float64(utf8.RuneCountInString(v.String())), " characters"
	case v.Kind() == reflect.Slice:
		return float64(v.Len()), " items"
	case v.CanInt():
		return float64(v.Int()), ""
	case v.CanUint():
		return float64(v.Uint()), ""
	}
	return v.Float(), ""
}

// checkRules finds unknown rules, and rules for another type.
func (s *shared) checkRules(t reflect.Type, f Field) error {
	for _, r := range f.rules {
		switch r.name {
		case "required", "omitempty":
		case "min", "max":
			if _, err := strconv.ParseFloat(r.arg, 64); err != nil || sized(f.Type) == "" {
				return fmt.Errorf("%v.%s: %s needs a number, and a field with text, a list or a number", t, f.Name, r.name)
			}
		default:
			c, ok := s.rules[r.name]
			if !ok {
				return fmt.Errorf("%v.%s: unknown rule %q", t, f.Name, r.name)
			}
			if c.t != f.Type {
				return fmt.Errorf("%v.%s: the rule %q is for %v, not %v", t, f.Name, r.name, c.t, f.Type)
			}
		}
	}
	return nil
}

// Normal reports whether this channel reads the field as a normal value, with its json name.
func (f Field) Normal(ch string) bool {
	kind, _, _ := channel.Tag(f.Tag, ch)
	return f.Name != "" && kind != "header" && kind != "cookie" && kind != "flag"
}

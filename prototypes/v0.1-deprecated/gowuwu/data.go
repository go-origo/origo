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
	"time"
	"unicode"
	"unicode/utf8"
)

// ---- errors ---------------------------------------------------------------

// Error is an error the caller may see. Each channel shows it in its own way. Every other
// error is logged and hidden from callers of channels. Go callers get it as it is.
type Error struct {
	Kind   Kind
	Detail string
	Fields []FieldError
	extra  []any
}

type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// Kind says what went wrong, with the same meaning on every channel.
type Kind string

const (
	KindInvalid         Kind = "invalid"         // the caller sent something wrong
	KindUnauthenticated Kind = "unauthenticated" // the caller must say who they are
	KindForbidden       Kind = "forbidden"       // the caller can't do this
	KindNotFound        Kind = "not_found"       // it doesn't exist
	KindConflict        Kind = "conflict"        // its current state doesn't allow this
	KindLimited         Kind = "limited"         // too many calls
	KindUnavailable     Kind = "unavailable"     // it could work later
	KindTimeout         Kind = "timeout"         // it took too long
	KindInternal        Kind = "internal"        // anything else
)

// These declare an error once, for the commands and for the docs.
func Invalid(detail string) *Error         { return &Error{Kind: KindInvalid, Detail: detail} }
func Unauthenticated(detail string) *Error { return &Error{Kind: KindUnauthenticated, Detail: detail} }
func Forbidden(detail string) *Error       { return &Error{Kind: KindForbidden, Detail: detail} }
func NotFound(detail string) *Error        { return &Error{Kind: KindNotFound, Detail: detail} }
func Conflict(detail string) *Error        { return &Error{Kind: KindConflict, Detail: detail} }
func Limited(detail string) *Error         { return &Error{Kind: KindLimited, Detail: detail} }
func Unavailable(detail string) *Error     { return &Error{Kind: KindUnavailable, Detail: detail} }
func Timeout(detail string) *Error         { return &Error{Kind: KindTimeout, Detail: detail} }

// With returns a copy that also says something to one channel, such as web.Status(402).
func (e *Error) With(v any) *Error {
	e2 := *e
	e2.extra = append(slices.Clone(e.extra), v)
	return &e2
}

// Find reads what With added. Channels use it.
func (e *Error) Find[T any]() (v T, ok bool) {
	for _, x := range slices.Backward(e.extra) {
		if v, ok = x.(T); ok {
			return
		}
	}
	return
}

func (e *Error) Error() string {
	s := e.Detail
	for _, f := range e.Fields {
		s += "\n  " + f.Field + " " + f.Message
	}
	return s
}

var errInternal = &Error{Kind: KindInternal, Detail: "internal error"}

// ---- names ----------------------------------------------------------------

// camel turns ID into id, UserID into userID and IDs into ids.
func camel(s string) string {
	r := []rune(s)
	if strings.HasSuffix(s, "s") && strings.ToUpper(s[:len(s)-1]) == s[:len(s)-1] {
		return strings.ToLower(s)
	}
	for i := range r {
		if !unicode.IsUpper(r[i]) || i > 0 && i+1 < len(r) && unicode.IsLower(r[i+1]) {
			break
		}
		r[i] = unicode.ToLower(r[i])
	}
	return string(r)
}

func norm(s string) string { return strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(s)) }

type member struct {
	reflect.StructField
	name  string
	index []int
}

// members lists the public fields of a struct. JSON, input, OpenAPI, CLI and MCP all use it,
// so they always agree on the names.
func members(t reflect.Type) (out []member) {
	for f := range t.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" || !f.IsExported() && !f.Anonymous {
			continue
		}
		if f.Anonymous && name == "" && f.Type.Kind() == reflect.Struct {
			for _, m := range members(f.Type) {
				m.index = append([]int{f.Index[0]}, m.index...)
				out = append(out, m)
			}
			continue
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = camel(f.Name)
		}
		out = append(out, member{f, name, f.Index})
	}
	return
}

// ---- JSON -----------------------------------------------------------------

var (
	textMarshalerT   = reflect.TypeFor[encoding.TextMarshaler]()
	textUnmarshalerT = reflect.TypeFor[encoding.TextUnmarshaler]()
	jsonMarshalerT   = reflect.TypeFor[json.Marshaler]()
	jsonMarshalerToT = reflect.TypeFor[json.MarshalerTo]()
	durationT        = reflect.TypeFor[time.Duration]()
)

func custom(t reflect.Type) bool {
	for _, i := range []reflect.Type{textMarshalerT, jsonMarshalerT, jsonMarshalerToT} {
		if t.Implements(i) || reflect.PointerTo(t).Implements(i) {
			return true
		}
	}
	return false
}

// camelJSON writes structs with the names from members. It needs no json tags.
var camelJSON = json.WithMarshalers(json.MarshalToFunc(func(e *jsontext.Encoder, p any) error {
	v := reflect.ValueOf(p)
	for v.Kind() == reflect.Pointer && !v.IsNil() {
		v = v.Elem()
	}
	if v.Type() == durationT {
		return e.WriteToken(jsontext.String(time.Duration(v.Int()).String()))
	}
	if v.Kind() != reflect.Struct || custom(v.Type()) {
		return errors.ErrUnsupported
	}
	if err := e.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	for _, m := range members(v.Type()) {
		f := v.FieldByIndex(m.index)
		if strings.Contains(m.Tag.Get("json"), ",omit") && (f.IsZero() || f.Kind() == reflect.Slice && f.Len() == 0) {
			continue
		}
		if err := e.WriteToken(jsontext.String(m.name)); err != nil {
			return err
		}
		if err := json.MarshalEncode(e, f.Interface()); err != nil {
			return err
		}
	}
	return e.WriteToken(jsontext.EndObject)
}))

// JSON encodes v with the framework's names. Channels use it for their output.
func JSON(v any) ([]byte, error) { return json.Marshal(v, camelJSON) }

var strict = json.JoinOptions(json.MatchCaseInsensitiveNames(true), json.RejectUnknownMembers(true),
	json.WithUnmarshalers(json.UnmarshalFunc(func(b []byte, d *time.Duration) (err error) {
		s, err := strconv.Unquote(string(b))
		if err == nil {
			*d, err = time.ParseDuration(s)
		}
		return err
	})))

// ---- fields ----------------------------------------------------------------

// Field is one input field. A channel decides where it comes from, and can use its own tags.
type Field struct {
	Name     string
	Type     reflect.Type
	Tag      reflect.StructTag
	Required bool
	rules    string
	index    []int
}

func fieldsOf(t reflect.Type) (fields []Field, err error) {
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("the input %v must be a struct", t)
	}
	var errs []error
	fail := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }
	names := map[string]string{}
	for _, m := range members(t) {
		f := Field{Name: m.name, Type: m.Type, Tag: m.Tag, index: m.index, rules: m.Tag.Get("validate")}
		if other, dup := names[norm(f.Name)]; dup {
			fail("%v.%s and %v.%s are both called %q: rename one", t, other, t, m.Name, f.Name)
		}
		names[norm(f.Name)] = m.Name
		for rule := range strings.SplitSeq(f.rules, ",") {
			key, arg, _ := strings.Cut(rule, "=")
			switch key {
			case "", "omitempty":
			case "required":
				f.Required = true
			case "min", "max":
				if _, err := strconv.ParseFloat(arg, 64); err != nil {
					fail("%v.%s: %q needs a number", t, m.Name, rule)
				}
			default:
				fail("%v.%s: the prototype doesn't know the rule %q", t, m.Name, rule)
			}
		}
		fields = append(fields, f)
	}
	return fields, errors.Join(errs...)
}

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

// Textual reports whether the field can be written as plain text.
func (f Field) Textual() bool { return textual(f.Type) }

// ---- reading --------------------------------------------------------------

// Raw is one value sent by the caller: plain text, repeated for a list, or JSON.
type Raw struct {
	Text []string
	JSON []byte
}

// ReadJSON reads a JSON object as input. Only the given fields are accepted, so a
// message can't set a field that its channel takes from somewhere else. A mistake in data is
// reported when the input is read, so rules run first.
func ReadJSON(data []byte, fields []Field) func(Field) (Raw, bool, error) {
	known, err := readJSON(data, fields)
	return func(f Field) (Raw, bool, error) {
		if err != nil {
			return Raw{}, false, err
		}
		v, ok := known[f.Name]
		return v, ok, nil
	}
}

func readJSON(data []byte, fields []Field) (map[string]Raw, error) {
	var all map[string]jsontext.Value
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &all); err != nil {
			return nil, Invalid("the input must be a valid JSON object")
		}
	}
	bad := Invalid("the input is not valid")
	known := map[string]Raw{}
	for key, v := range all {
		i := slices.IndexFunc(fields, func(f Field) bool { return strings.EqualFold(f.Name, key) })
		switch {
		case i < 0:
			bad.Fields = append(bad.Fields, FieldError{key, "is not a known field"})
		case known[fields[i].Name].JSON != nil:
			bad.Fields = append(bad.Fields, FieldError{fields[i].Name, "is repeated"})
		default:
			known[fields[i].Name] = Raw{JSON: v}
		}
	}
	if bad.Fields != nil {
		return nil, bad
	}
	return known, nil
}

func (c *Command) decode(call *Call) error {
	bad := &Error{Kind: KindInvalid, Detail: "the input is not valid"}
	in := reflect.ValueOf(call.in).Elem()
	for _, f := range c.fields {
		if call.req.Read == nil {
			break
		}
		raw, ok, err := call.req.Read(f)
		if err != nil {
			return err
		}
		if ok {
			if err := set(in.FieldByIndex(f.index), raw); err != nil {
				bad.Fields = append(bad.Fields, FieldError{f.Name, "must be " + describe(f.Type)})
			}
		}
	}
	if bad.Fields != nil {
		return bad
	}
	if t, ok := call.in.(interface{ InTransform(context.Context) error }); ok {
		if err := t.InTransform(call); err != nil {
			return err
		}
	}
	for _, f := range c.fields {
		if msg := f.check(in.FieldByIndex(f.index)); msg != "" {
			bad.Fields = append(bad.Fields, FieldError{f.Name, msg})
		}
	}
	if bad.Fields != nil {
		return bad
	}
	return nil
}

func set(v reflect.Value, raw Raw) error {
	if raw.JSON != nil {
		return json.Unmarshal(raw.JSON, v.Addr().Interface(), strict)
	}
	if u, ok := v.Addr().Interface().(encoding.TextUnmarshaler); ok {
		return u.UnmarshalText([]byte(raw.Text[0]))
	}
	if v.Kind() == reflect.Slice {
		v.Set(reflect.MakeSlice(v.Type(), len(raw.Text), len(raw.Text)))
		for i, s := range raw.Text {
			if err := set(v.Index(i), Raw{Text: []string{s}}); err != nil {
				return err
			}
		}
		return nil
	}
	s := raw.Text[0]
	switch k := v.Kind(); {
	case k == reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		return set(v.Elem(), raw)
	case v.Type() == durationT:
		d, err := time.ParseDuration(s)
		v.SetInt(int64(d))
		return err
	case k == reflect.String:
		v.SetString(s)
	case k == reflect.Bool:
		b, err := strconv.ParseBool(s)
		v.SetBool(b)
		return err
	case v.CanInt():
		n, err := strconv.ParseInt(s, 10, v.Type().Bits())
		v.SetInt(n)
		return err
	case v.CanUint():
		n, err := strconv.ParseUint(s, 10, v.Type().Bits())
		v.SetUint(n)
		return err
	case v.CanFloat():
		n, err := strconv.ParseFloat(s, v.Type().Bits())
		v.SetFloat(n)
		return err
	}
	return nil
}

func describe(t reflect.Type) string {
	if t == durationT {
		return "a duration such as 1m30s"
	}
	switch k := t.Kind(); {
	case k == reflect.Pointer:
		return describe(t.Elem())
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

// check is a small stand-in for go-playground/validator. Messages never include the value.
func (f Field) check(v reflect.Value) string {
	for rule := range strings.SplitSeq(f.rules, ",") {
		key, arg, _ := strings.Cut(rule, "=")
		if key == "required" && v.IsZero() {
			return "is required"
		}
		if key == "omitempty" && v.IsZero() {
			return ""
		}
		if key != "min" && key != "max" {
			continue
		}
		for v.Kind() == reflect.Pointer && !v.IsNil() {
			v = v.Elem()
		}
		var n float64
		var unit string
		switch {
		case v.Kind() == reflect.String:
			n, unit = float64(utf8.RuneCountInString(v.String())), " characters"
		case v.Kind() == reflect.Slice:
			n, unit = float64(v.Len()), " items"
		case v.CanInt():
			n = float64(v.Int())
		case v.CanUint():
			n = float64(v.Uint())
		case v.CanFloat():
			n = v.Float()
		default:
			continue
		}
		limit, _ := strconv.ParseFloat(arg, 64)
		if key == "min" && n < limit {
			return "must be at least " + arg + unit
		}
		if key == "max" && n > limit {
			return "must be at most " + arg + unit
		}
	}
	return ""
}

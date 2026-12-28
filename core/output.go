package core

import (
	"encoding"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/go-origo/origo/internal/channel"
)

// Output says which part of an output is the result, and which fields have a tag of HTTP.
type Output struct {
	Result     reflect.Type // nil without a result
	NoDuration bool         // true when Result's static type graph cannot contain time.Duration
	HeaderOnly bool         // HTTP sends Result in a header and no body: the URL of a Redirect
	Headers    []Field      // Name is the header
	Statuses   []int
	status     []int
	index      []int
	canPtr     bool
	err        error
}

// Output returns the response metadata validated during Build.
func (c *Info) Output() *Output { return c.output }

// Of is the result inside an output.
func (o *Output) Of(out any) any {
	if o.index == nil {
		return out
	}
	return reflect.ValueOf(out).FieldByIndex(o.index).Interface()
}

// Status is the one that the command has chosen, or 0.
func (o *Output) Status(out any) int {
	if o.status == nil {
		return 0
	}
	return int(reflect.ValueOf(out).FieldByIndex(o.status).Int())
}

// Value is the value of one of Headers.
func (o *Output) Value(out any, f Field) reflect.Value {
	return reflect.ValueOf(out).FieldByIndex(f.index)
}

// readOutputType: either no field has a tag of HTTP or result, and everything is the result,
// or they all have one. Otherwise a forgotten tag could send a token to the client.
func readOutputType(t reflect.Type) *Output {
	whole := &Output{Result: t}
	if t == reflect.TypeFor[NoOutput]() {
		return &Output{}
	}
	if err := checkOutputEmbedding(t, map[reflect.Type]bool{}); err != nil {
		whole.err = err
		return whole
	}
	if t.Kind() != reflect.Struct || !replyTags(t, false, map[reflect.Type]bool{}) {
		if replyTags(t, true, map[reflect.Type]bool{}) {
			whole.err = fmt.Errorf("%v has tags of a reply inside a list or another struct: they would be ignored", t)
		}
		if whole.err == nil && whole.Result != nil {
			whole.NoDuration = !containsDurationOrInterface(whole.Result, nil)
			whole.canPtr = whole.index == nil && whole.status == nil && len(whole.Headers) == 0 &&
				t.Kind() != reflect.Pointer && t.Kind() != reflect.Interface &&
				!hasPtrOnlyMarshaler(t, nil)
		}
		return whole
	}
	o := &Output{}
	tagged := false
	var untagged []string
	var walk func(in reflect.Type, at []int)
	fail := func(f string, a ...any) { o.err = errors.Join(o.err, fmt.Errorf(f, a...)) }
	walk = func(in reflect.Type, at []int) {
		for f := range in.Fields() {
			index := append(slices.Clone(at), f.Index...)
			if err := channel.Check(f.Tag, channel.Output); err != nil {
				fail("%v.%s: %w", t, f.Name, err)
				continue
			}
			kind, value, isHTTP := channel.Tag(f.Tag, "http")
			result, isResult := f.Tag.Lookup("result")
			switch {
			case isHTTP && isResult || isResult && (result != "*" || tagged && o.Result != nil):
				fail("%v.%s: an output has only one result:\"*\", and nothing beside it", t, f.Name)
			case (isHTTP || isResult) && !f.IsExported():
				fail("%v.%s has a tag, so it must be exported", t, f.Name)
			case isResult:
				if replyTags(f.Type, true, map[reflect.Type]bool{}) {
					fail("%v.%s is the whole result, so the tags inside %v would be ignored", t, f.Name, f.Type)
				}
				o.Result, o.index, tagged = f.Type, index, true
			case kind == "status":
				if f.Type.Kind() != reflect.Int || o.status != nil {
					fail("%v.%s must be an int, and the only status", t, f.Name)
				}
				for status := range strings.SplitSeq(value, ",") {
					n, _ := strconv.Atoi(status)
					if slices.Contains(o.Statuses, n) {
						fail("%v.%s has duplicate HTTP status %d", t, f.Name, n)
						continue
					}
					o.Statuses = append(o.Statuses, n)
				}
				o.status, tagged = index, true
			case isHTTP:
				if !headerType(f.Type, value) {
					fail("%v.%s (%v) cannot be written as HTTP header %q", t, f.Name, f.Type, value)
				}
				o.Headers, tagged = append(o.Headers, Field{Name: value, Type: f.Type, Tag: f.Tag, index: index}), true
			case !f.IsExported() && !f.Anonymous || f.Tag.Get("json") == "-":
			case f.Anonymous && f.Type.Kind() == reflect.Struct && replyTags(f.Type, false, map[reflect.Type]bool{}):
				walk(f.Type, index)
			default:
				untagged = append(untagged, f.Name)
			}
		}
	}
	walk(t, nil)
	if len(untagged) > 0 {
		fail("%v.%s has no tag, but other fields do: add result:\"*\" if it is the result, or the tag of a channel", t, untagged[0])
	}
	if index, ok := redirectIn(t); ok && o.Result == nil {
		url, _ := redirectT.FieldByName("URL")
		o.Result, o.index, o.HeaderOnly = url.Type, slices.Concat(index, url.Index), true
	}
	if o.err == nil && o.Result != nil {
		o.NoDuration = !containsDurationOrInterface(o.Result, nil)
	}
	return o
}

func isUnnamedPrimitive(t reflect.Type) bool {
	if t.PkgPath() != "" {
		return false
	}
	k := t.Kind()
	return k == reflect.Bool || (k >= reflect.Int && k <= reflect.Uintptr) ||
		k == reflect.Float32 || k == reflect.Float64 || k == reflect.String
}

var ptrMarshalerTypes = []reflect.Type{
	reflect.TypeFor[json.Marshaler](),
	reflect.TypeFor[json.MarshalerTo](),
	reflect.TypeFor[encoding.TextMarshaler](),
}

// hasPtrOnlyMarshaler reports whether passing *T instead of T to encoding/json/v2
// would enable a pointer-receiver marshaler that would not run on an unaddressable T.
func hasPtrOnlyMarshaler(t reflect.Type, seen map[reflect.Type]bool) bool {
	if isUnnamedPrimitive(t) {
		return false
	}
	if seen != nil && seen[t] {
		return false
	}
	ptr := reflect.PointerTo(t)
	for _, iface := range ptrMarshalerTypes {
		if ptr.Implements(iface) && !t.Implements(iface) {
			return true
		}
	}
	switch t.Kind() {
	case reflect.Array:
		if isUnnamedPrimitive(t.Elem()) {
			return false
		}
		if seen == nil {
			seen = map[reflect.Type]bool{}
		}
		seen[t] = true
		return hasPtrOnlyMarshaler(t.Elem(), seen)
	case reflect.Struct:
		for f := range t.Fields() {
			if !f.IsExported() && !f.Anonymous {
				continue
			}
			if f.Tag.Get("json") == "-" && !f.Anonymous {
				continue
			}
			if isUnnamedPrimitive(f.Type) {
				continue
			}
			if seen == nil {
				seen = map[reflect.Type]bool{}
				seen[t] = true
			}
			if hasPtrOnlyMarshaler(f.Type, seen) {
				return true
			}
		}
	}
	return false
}

func containsDurationOrInterface(t reflect.Type, seen map[reflect.Type]bool) bool {
	if t == durationT || t.Kind() == reflect.Interface {
		return true
	}
	if isUnnamedPrimitive(t) {
		return false
	}
	if seen != nil && seen[t] {
		return false
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array:
		if elem := t.Elem(); elem == durationT || elem.Kind() == reflect.Interface {
			return true
		} else if isUnnamedPrimitive(elem) {
			return false
		}
		if seen == nil {
			seen = map[reflect.Type]bool{}
		}
		seen[t] = true
		return containsDurationOrInterface(t.Elem(), seen)
	case reflect.Map:
		if t.Key() == durationT || t.Key().Kind() == reflect.Interface ||
			t.Elem() == durationT || t.Elem().Kind() == reflect.Interface {
			return true
		}
		if isUnnamedPrimitive(t.Key()) && isUnnamedPrimitive(t.Elem()) {
			return false
		}
		if seen == nil {
			seen = map[reflect.Type]bool{}
		}
		seen[t] = true
		return containsDurationOrInterface(t.Key(), seen) || containsDurationOrInterface(t.Elem(), seen)
	case reflect.Struct:
		for f := range t.Fields() {
			if !f.IsExported() && !f.Anonymous {
				continue
			}
			if f.Tag.Get("json") == "-" && !f.Anonymous {
				continue
			}
			if f.Type == durationT || f.Type.Kind() == reflect.Interface {
				return true
			}
			if isUnnamedPrimitive(f.Type) {
				continue
			}
			if seen == nil {
				seen = map[reflect.Type]bool{}
				seen[t] = true
			}
			if containsDurationOrInterface(f.Type, seen) {
				return true
			}
		}
	}
	return false
}

func checkOutputEmbedding(t reflect.Type, seen map[reflect.Type]bool) error {
	if seen[t] {
		return nil
	}
	seen[t] = true
	switch t.Kind() {
	case reflect.Pointer, reflect.Array, reflect.Slice, reflect.Map:
		return checkOutputEmbedding(t.Elem(), seen)
	case reflect.Struct:
		for f := range t.Fields() {
			if f.Anonymous && f.Type.Kind() == reflect.Pointer {
				return fmt.Errorf("%v.%s: embed output fields by value", t, f.Name)
			}
			if f.IsExported() && f.Tag.Get("json") != "-" {
				if err := checkOutputEmbedding(f.Type, seen); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// checkEncrypted fails for a hash.Encrypted that the JSON of t would hold, which
// always fails to encode, so that a forgotten tag stops Build and not a request.
func checkEncrypted(t reflect.Type, seen map[reflect.Type]bool) error {
	if seen[t] {
		return nil
	}
	seen[t] = true
	if channel.IsEncrypted(t) {
		return fmt.Errorf("%v stays on the server, so it is no output: return what the client needs", t)
	}
	ptr := reflect.PointerTo(t)
	if slices.ContainsFunc(jsonWriters, func(i reflect.Type) bool { return ptr.Implements(i) }) {
		return nil // it chooses what it writes
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Array, reflect.Slice, reflect.Map:
		return checkEncrypted(t.Elem(), seen)
	case reflect.Struct:
		for f := range t.Fields() {
			if !f.IsExported() && !f.Anonymous || f.Tag.Get("json") == "-" {
				continue
			}
			ft := f.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if channel.IsEncrypted(ft) {
				return fmt.Errorf(`%v.%s: %v stays on the server: tag the field json:"-"`, t, f.Name, ft)
			}
			if err := checkEncrypted(f.Type, seen); err != nil {
				return err
			}
		}
	}
	return nil
}

func headerType(t reflect.Type, name string) bool {
	if t.Kind() == reflect.Pointer {
		if t.Elem().Kind() == reflect.Pointer {
			return false
		}
		return headerType(t.Elem(), name)
	}
	if t == durationT && strings.EqualFold(name, "Retry-After") {
		return false
	}
	if implementsHeaderText(t) {
		return true
	}
	if t.Kind() == reflect.Slice {
		elem := t.Elem()
		return elem.Kind() == reflect.String || implementsHeaderText(elem)
	}
	switch k := t.Kind(); {
	case k == reflect.String, k == reflect.Bool, k >= reflect.Int && k <= reflect.Uintptr, k == reflect.Float32 || k == reflect.Float64:
		return true
	default:
		return false
	}
}

// A pointer Stringer method covers both Cookie values and Cookie pointers.
func implementsHeaderText(t reflect.Type) bool {
	ptr := reflect.PointerTo(t)
	return t.Implements(reflect.TypeFor[fmt.Stringer]()) || ptr.Implements(reflect.TypeFor[fmt.Stringer]()) ||
		t.Implements(reflect.TypeFor[encoding.TextMarshaler]()) || ptr.Implements(reflect.TypeFor[encoding.TextMarshaler]())
}

func replyTags(t reflect.Type, deep bool, seen map[reflect.Type]bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	if deep {
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array:
			return replyTags(t.Elem(), deep, seen)
		case reflect.Map:
			return replyTags(t.Key(), deep, seen) || replyTags(t.Elem(), deep, seen)
		}
	}
	if t.Kind() != reflect.Struct {
		return false
	}
	for f := range t.Fields() {
		_, isResult := f.Tag.Lookup("result")
		_, _, isHTTP := channel.Tag(f.Tag, "http")
		if isResult || isHTTP || channel.Check(f.Tag, channel.Output) != nil ||
			(deep || f.Anonymous) && replyTags(f.Type, deep, seen) {
			return true
		}
	}
	return false
}

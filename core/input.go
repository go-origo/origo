package core

import (
	"encoding"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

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
	Name      string // "" without json
	Type      reflect.Type
	Tag       reflect.StructTag
	Required  bool
	ext       string
	isExt     bool
	rules     []rule
	index     []int
	singleIdx int
}

type rule struct{ name, arg string }

type inputType struct {
	fields   []Field
	embedded []reflect.Type
	err      error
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
		binaryHeader := channel.GRPCBinaryHeader(sf.Tag) && sf.Type.Kind() == reflect.Slice && sf.Type.Elem().Kind() == reflect.Uint8
		f := Field{Name: name, Type: sf.Type, Tag: sf.Tag, ext: ext, isExt: isExt, index: index, singleIdx: singleIndex(index)}
		if err := channel.Check(sf.Tag, channel.Input); err != nil {
			in.fail("%v.%s: %w", top, sf.Name, err)
			continue
		}
		switch {
		case sf.Anonymous && embedsSometimes(sf.Type):
			in.fail("%v.%s: core.Sometimes can't be embedded: use a named field", top, sf.Name)
			continue
		case sf.Anonymous && sf.Type.Kind() == reflect.Pointer:
			in.fail("%v.%s: embedded pointer fields are not supported", top, sf.Name)
			continue
		case sf.Anonymous && !isExt && name == "" && !tagged:
			if sf.Type.Kind() != reflect.Struct {
				in.fail("%v.%s: only a struct can be embedded in an input", top, sf.Name)
			} else {
				in.embedded = append(in.embedded, sf.Type)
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
		case channel.IsOutside(sf.Tag) && !f.Textual() && !binaryHeader:
			in.fail("%v.%s (%v) can't come from a header, a cookie or a flag: use a simple type", top, sf.Name, sf.Type)
			continue
		}
		if sf.Type.Kind() == reflect.Pointer {
			if _, ok := sometimesElem(sf.Type.Elem()); ok {
				in.fail("%v.%s: use core.Sometimes[*T], not a pointer to core.Sometimes", top, sf.Name)
				continue
			}
		}
		f.rules = readRules(sf.Tag)
		// A Sometimes field may be left out, so required only means "not empty, if sent".
		f.Required = !f.Sometimes() && slices.ContainsFunc(f.rules, func(r rule) bool { return r.name == "required" })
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
		if err := errors.Join(noSometimesIn(t, t.Key()), noSometimesIn(t, t.Elem())); err != nil {
			return err
		}
		return errors.Join(s.nested(top, t.Key(), seen), s.nested(top, t.Elem(), seen))
	case reflect.Pointer, reflect.Slice, reflect.Array:
		if err := noSometimesIn(t, t.Elem()); err != nil {
			return err
		}
		return s.nested(top, t.Elem(), seen)
	case reflect.Struct:
	default:
		return nil
	}
	if elem, ok := sometimesElem(t); ok {
		return s.nested(top, elem, seen)
	}
	for f := range t.Fields() {
		if f.Anonymous && embedsSometimes(f.Type) {
			return fmt.Errorf("%v.%s: core.Sometimes can't be embedded: use a named field", t, f.Name)
		}
	}
	custom := reads(t)
	var customSeen map[reflect.Type]bool
	if custom {
		customSeen = map[reflect.Type]bool{t: true}
	}
	for f := range t.Fields() {
		if f.Anonymous && f.Type.Kind() == reflect.Pointer {
			return fmt.Errorf("%v.%s: embedded pointer fields are not supported", t, f.Name)
		}
		if custom {
			if err := s.checkResolverTypes(top, f.Type, customSeen); err != nil {
				return err
			}
			continue
		}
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

// noSometimesIn rejects a Sometimes inside a pointer, slice, array or map: presence only
// means something for a field of a struct.
func noSometimesIn(container, elem reflect.Type) error {
	if _, ok := sometimesElem(elem); ok {
		return fmt.Errorf("%v: core.Sometimes works only as a struct field", container)
	}
	return nil
}

func (s *shared) checkResolverTypes(top, t reflect.Type, seen map[reflect.Type]bool) error {
	if seen[t] {
		return nil
	}
	seen[t] = true
	if err := s.onlyResolver(top, t); err != nil {
		return err
	}
	switch t.Kind() {
	case reflect.Map:
		return errors.Join(s.checkResolverTypes(top, t.Key(), seen), s.checkResolverTypes(top, t.Elem(), seen))
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return s.checkResolverTypes(top, t.Elem(), seen)
	case reflect.Struct:
		for f := range t.Fields() {
			if err := s.checkResolverTypes(top, f.Type, seen); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *shared) onlyResolver(top, t reflect.Type) error {
	if t.Name() != "" && t.PkgPath() == "" {
		return nil
	}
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
	if elem, ok := sometimesElem(t); ok {
		return textType(elem, append(path, t), element)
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

func singleIndex(index []int) int {
	if len(index) == 1 {
		return index[0]
	}
	return -1
}

func fieldAt(v reflect.Value, singleIdx int, index []int) reflect.Value {
	if singleIdx >= 0 {
		return v.Field(singleIdx)
	}
	return v.FieldByIndex(index)
}

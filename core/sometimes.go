package core

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"reflect"
	"strings"
)

// Sometimes holds an input field the client may leave out, so a command can tell an
// absent field from a zero value, as a PATCH needs:
//
//	type EditTodo struct {
//		ID    int                    `json:"id"`
//		Title core.Sometimes[string] `json:"title" validate:"required,max=100"`
//	}
//
//	if title, ok := in.Title.Get(); ok {
//		// the client sent a title
//	}
//
// An absent field is never required and skips its validation rules. A sent one is
// Present and its rules run on Value, so required means "not empty, if sent". A JSON
// null counts as sent: use Sometimes[*T] to tell null (Present, nil Value) from absent.
// The schema lists the field as T, not required. Outputs omit an absent Sometimes
// tagged omitzero.
type Sometimes[T any] struct {
	Value   T
	Present bool
}

// Some returns a present value, for Call and tests.
func Some[T any](v T) Sometimes[T] { return Sometimes[T]{Value: v, Present: true} }

// Get returns the value and whether the client sent it.
func (s Sometimes[T]) Get() (T, bool) { return s.Value, s.Present }

// Or returns the value when present, otherwise fallback.
func (s Sometimes[T]) Or(fallback T) T {
	if s.Present {
		return s.Value
	}
	return fallback
}

// IsZero reports whether the value is absent, so omitzero drops it from outputs.
func (s Sometimes[T]) IsZero() bool { return !s.Present }

// MarshalJSONTo writes the value, or null when absent.
func (s Sometimes[T]) MarshalJSONTo(enc *jsontext.Encoder) error {
	if !s.Present {
		return enc.WriteToken(jsontext.Null)
	}
	return json.MarshalEncode(enc, s.Value)
}

// UnmarshalJSONFrom marks the value present and decodes it, with the decoder's options.
func (s *Sometimes[T]) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	s.Present = true
	return json.UnmarshalDecode(dec, &s.Value)
}

func (Sometimes[T]) sometimesMarker() {}

type sometimesType interface{ sometimesMarker() }

var (
	sometimesT   = reflect.TypeFor[sometimesType]()
	sometimesPkg = reflect.TypeFor[Sometimes[int]]().PkgPath()
)

// Fields of Sometimes, by index, for reflection.
const (
	sometimesValue   = 0
	sometimesPresent = 1
)

// SometimesElem returns T when t is exactly a core.Sometimes[T]. A struct that only
// embeds one gets its methods by promotion, so the name and package are checked too.
// Channels and tests use it to see through the wrapper.
func SometimesElem(t reflect.Type) (reflect.Type, bool) {
	if t == nil || t.Kind() != reflect.Struct || t.PkgPath() != sometimesPkg ||
		!strings.HasPrefix(t.Name(), "Sometimes[") || !t.Implements(sometimesT) {
		return nil, false
	}
	return t.Field(sometimesValue).Type, true
}

func sometimesElem(t reflect.Type) (reflect.Type, bool) { return SometimesElem(t) }

// embedsSometimes reports whether t, or the pointer it holds, is a core.Sometimes.
// Embedding one would promote its JSON methods and silently drop presence.
func embedsSometimes(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	_, ok := sometimesElem(t)
	return ok
}

// ValueType returns the type the client writes: T for a Sometimes[T], else the field's
// type. Channels use it for flags, help and parameter schemas.
func (f Field) ValueType() reflect.Type {
	if elem, ok := sometimesElem(f.Type); ok {
		return elem
	}
	return f.Type
}

// Sometimes reports whether the client may leave the field out (a Sometimes[T]).
func (f Field) Sometimes() bool {
	_, ok := sometimesElem(f.Type)
	return ok
}

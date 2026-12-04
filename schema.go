package gowuwu

import (
	"encoding"
	"encoding/json/v2"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// Schemas turns Go types into schemas, with the names of their json tags.
type Schemas struct {
	s     *shared
	ref   string
	names map[string]reflect.Type
}

// Schemas starts a set. ref is where the document keeps the named types.
func (b *Built) Schemas(ref string) *Schemas {
	return &Schemas{b.s, ref, map[string]reflect.Type{}}
}

// Named returns the named types used so far.
func (s *Schemas) Named() map[string]*Schema {
	out := map[string]*Schema{}
	for done := -1; done != len(out); { // writing one can add others
		done = len(out)
		for name, t := range s.names {
			if out[name] == nil {
				out[name] = s.object(t)
			}
		}
	}
	return out
}

// Object is an object with these fields of an input.
func (s *Schemas) Object(fields []Field) *Schema {
	o := &Schema{Type: "object", Properties: map[string]*Schema{}}
	for _, f := range fields {
		o.Properties[f.Name] = s.Field(f)
		if f.Required {
			o.Required = append(o.Required, f.Name)
		}
	}
	return o
}

// Field is one field, with min and max.
func (s *Schemas) Field(f Field) *Schema {
	o := *s.Type(f.Type)
	for _, r := range f.rules {
		limit, err := strconv.ParseFloat(r.arg, 64)
		if err != nil || r.name != "min" && r.name != "max" {
			continue
		}
		n := int(limit)
		switch kind, low := sized(f.Type), r.name == "min"; {
		case kind == "length" && low:
			o.MinLength = &n
		case kind == "length":
			o.MaxLength = &n
		case kind == "items" && low:
			o.MinItems = &n
		case kind == "items":
			o.MaxItems = &n
		case low:
			o.Minimum = &limit
		default:
			o.Maximum = &limit
		}
	}
	return &o
}

var jsonWriters = []reflect.Type{reflect.TypeFor[json.Marshaler](), reflect.TypeFor[json.MarshalerTo]()}

// Type is the schema of any type.
func (s *Schemas) Type(t reflect.Type) *Schema {
	return s.describe(t, nil)
}

func (s *Schemas) describe(t reflect.Type, pathTypes []reflect.Type) *Schema {
	if slices.Contains(pathTypes, t) {
		return &Schema{}
	}
	if known := s.s.types[t]; known != nil {
		return known
	}
	ptr := reflect.PointerTo(t)
	switch k := t.Kind(); {
	case t == durationT:
		return &Schema{Type: "string", Format: "duration"}
	case t == timeT:
		return &Schema{Type: "string", Format: "date-time"}
	case k == reflect.Pointer:
		return s.describe(t.Elem(), append(pathTypes, t))
	case slices.ContainsFunc(jsonWriters, func(i reflect.Type) bool { return ptr.Implements(i) }):
		return &Schema{}
	case ptr.Implements(reflect.TypeFor[encoding.TextMarshaler]()):
		return &Schema{Type: "string"}
	case k == reflect.Bool:
		return &Schema{Type: "boolean"}
	case k == reflect.String:
		return &Schema{Type: "string"}
	case k >= reflect.Int && k <= reflect.Uintptr:
		return &Schema{Type: "integer"}
	case k == reflect.Float32 || k == reflect.Float64:
		return &Schema{Type: "number"}
	case k == reflect.Slice && t.Elem().Kind() == reflect.Uint8:
		return &Schema{Type: "string", Format: "byte"}
	case k == reflect.Slice || k == reflect.Array:
		return &Schema{Type: "array", Items: s.describe(t.Elem(), append(pathTypes, t))}
	case k == reflect.Map:
		return &Schema{Type: "object", AdditionalProperties: s.describe(t.Elem(), append(pathTypes, t))}
	case k != reflect.Struct:
		return &Schema{}
	case t.Name() == "":
		return s.object(t)
	}
	name := strings.NewReplacer("[", "_", "]", "", "/", "_", "*", "", ",", "_").Replace(t.Name())
	if other := s.names[name]; other != nil && other != t {
		base := path.Base(t.PkgPath()) + "." + name
		name = base
		for i := 2; s.names[name] != nil && s.names[name] != t; i++ {
			name = base + strconv.Itoa(i)
		}
	}
	s.names[name] = t
	return &Schema{Ref: s.ref + name}
}

func (s *Schemas) object(t reflect.Type) *Schema {
	o := &Schema{Type: "object", Properties: map[string]*Schema{}}
	var walk func(t reflect.Type)
	walk = func(t reflect.Type) {
		for f := range t.Fields() {
			name, options, _ := strings.Cut(f.Tag.Get("json"), ",")
			switch {
			case name == "-" || !f.IsExported() && !f.Anonymous:
				continue
			case f.Anonymous && name == "" && f.Type.Kind() == reflect.Struct:
				walk(f.Type)
				continue
			case name == "":
				name = f.Name
			}
			o.Properties[name] = s.Type(f.Type)
			opts := strings.Split(options, ",")
			if !slices.Contains(opts, "omitempty") && !slices.Contains(opts, "omitzero") {
				o.Required = append(o.Required, name)
			}
		}
	}
	walk(t)
	return o
}

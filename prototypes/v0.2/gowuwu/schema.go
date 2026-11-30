package gowuwu

import (
	"path"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// Schemas turns Go types into JSON Schema, with the names used by JSON and by every channel.
// Channels use it for their own documents: web for OpenAPI and mcp for its tools.
type Schemas struct {
	names map[string]reflect.Type
	ref   string
}

// NewSchemas starts a set of schemas. ref is where the document keeps the named types, such
// as "#/components/schemas/".
func NewSchemas(ref string) *Schemas { return &Schemas{map[string]reflect.Type{}, ref} }

// InputSchema is one JSON schema for these input fields.
func InputSchema(fields []Field) map[string]any {
	s := NewSchemas("#/$defs/")
	o := s.Object(fields)
	if defs := s.Named(); len(defs) > 0 {
		o["$defs"] = defs
	}
	return o
}

// Named returns every named type used so far.
func (s *Schemas) Named() map[string]any {
	out := map[string]any{}
	for done := -1; done != len(out); { // writing one can add others
		done = len(out)
		for name, t := range s.names {
			if out[name] == nil {
				out[name] = s.members(t)
			}
		}
	}
	return out
}

// Object is an object with these input fields. Field is one of them, with its rules.
func (s *Schemas) Object(fields []Field) map[string]any {
	props := map[string]any{}
	required := []string{}
	for _, f := range fields {
		props[f.Name] = s.Field(f)
		if f.Required {
			required = append(required, f.Name)
		}
	}
	return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
}

func (s *Schemas) Field(f Field) map[string]any {
	o := s.Type(f.Type)
	for rule := range strings.SplitSeq(f.rules, ",") {
		key, arg, _ := strings.Cut(rule, "=")
		n, err := strconv.ParseFloat(arg, 64)
		if err != nil || key != "min" && key != "max" {
			continue
		}
		suffix := map[any]string{"string": "Length", "array": "Items"}[o["type"]]
		if suffix == "" {
			key += "imum"
		}
		o[key+suffix] = n
	}
	return o
}

// Type is the schema of any type, such as an output.
func (s *Schemas) Type(t reflect.Type) map[string]any {
	type object = map[string]any
	switch k := t.Kind(); {
	case t == reflect.TypeFor[time.Time]():
		return object{"type": "string", "format": "date-time"}
	case t == durationT:
		return object{"type": "string", "example": "1m30s"}
	case k == reflect.Pointer:
		return s.Type(t.Elem())
	case custom(t):
		return object{}
	case k == reflect.Bool:
		return object{"type": "boolean"}
	case k == reflect.String:
		return object{"type": "string"}
	case k >= reflect.Int && k <= reflect.Uintptr:
		return object{"type": "integer"}
	case k == reflect.Float32 || k == reflect.Float64:
		return object{"type": "number"}
	case k == reflect.Slice || k == reflect.Array:
		return object{"type": "array", "items": s.Type(t.Elem())}
	case k == reflect.Map:
		return object{"type": "object", "additionalProperties": s.Type(t.Elem())}
	case k != reflect.Struct:
		return object{}
	case t.Name() == "":
		return s.members(t)
	}
	name := strings.NewReplacer("[", "_", "]", "", "/", "_", "*", "", ",", "_").Replace(t.Name())
	if other := s.names[name]; other != nil && other != t { // same name, other package
		name = path.Base(t.PkgPath()) + "." + name
	}
	s.names[name] = t
	return object{"$ref": s.ref + name}
}

func (s *Schemas) members(t reflect.Type) map[string]any {
	props := map[string]any{}
	required := []string{}
	for _, m := range members(t) {
		props[m.name] = s.Type(m.Type)
		if !strings.Contains(m.Tag.Get("json"), ",omit") {
			required = append(required, m.name)
		}
	}
	return map[string]any{"type": "object", "properties": props, "required": required}
}

// Members is the schema of a struct, without a name of its own.
func (s *Schemas) Members(t reflect.Type) map[string]any { return s.members(t) }

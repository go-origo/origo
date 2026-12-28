package core

import (
	"encoding"
	"encoding/json/v2"
	"maps"
	"math"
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
	nulls bool
}

// Schemas starts a set. ref is where the document keeps the named types.
func (b *Built) Schemas(ref string) *Schemas {
	return &Schemas{s: b.s, ref: ref, names: map[string]reflect.Type{}}
}

// WithNulls makes s describe a pointer that is always encoded as its type or null:
// a result, an element, and a field without omitempty or omitzero. It returns s.
func (s *Schemas) WithNulls() *Schemas {
	s.nulls = true
	return s
}

// orNull is o, the schema of t, or null when t is a pointer and s has nulls.
func (s *Schemas) orNull(t reflect.Type, o *Schema) *Schema {
	if !s.nulls || t.Kind() != reflect.Pointer {
		return o
	}
	return &Schema{OneOf: []*Schema{o, {Type: "null"}}}
}

// Named returns the named types used so far.
func (s *Schemas) Named() map[string]*Schema {
	out := map[string]*Schema{}
	for done := -1; done != len(out); { // writing one can add others
		done = len(out)
		for _, name := range slices.Sorted(maps.Keys(s.names)) {
			if out[name] == nil {
				out[name] = s.object(s.names[name], nil)
			}
		}
	}
	return out
}

// Package returns the last element of the import path of the named type name.
func (s *Schemas) Package(name string) string {
	if t := s.names[name]; t != nil {
		return path.Base(t.PkgPath())
	}
	return ""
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
	slices.Sort(o.Required)
	return o
}

// Field describes a field and its validation constraints.
func (s *Schemas) Field(f Field) *Schema {
	return s.field(f, nil)
}

func (s *Schemas) field(f Field, pathTypes []reflect.Type) *Schema {
	// A Sometimes[*T] accepts an explicit null, so clients must be able to send one.
	nullable := f.Sometimes() && f.ValueType().Kind() == reflect.Pointer
	f.Type = f.ValueType()
	o := s.fieldValue(f, pathTypes)
	if nullable {
		return &Schema{OneOf: []*Schema{o, {Type: "null"}}}
	}
	return o
}

func (s *Schemas) fieldValue(f Field, pathTypes []reflect.Type) *Schema {
	o := *s.describe(f.Type, pathTypes)
	base := indirectType(f.Type)
	quoted := f.quoted()
	if quoted {
		o = Schema{Type: "string", Pattern: quotedPattern(base)}
	}
	for _, r := range f.rules {
		c, err := compileRule(r, f.Type, s.s.rules)
		if err != nil {
			continue
		}
		switch r.name {
		case "min", "max", "len", "gt", "gte", "lt", "lte":
			switch {
			case base == durationT || quoted:
				o.Description = strings.TrimSpace(o.Description + " Value " + c.message + ".")
			case sized(base) == "length":
				schemaLength(&o.MinLength, &o.MaxLength, c)
			case sized(base) == "items":
				if o.Type != "string" {
					schemaLength(&o.MinItems, &o.MaxItems, c)
				}
			default:
				switch r.name {
				case "min", "gte":
					raise(&o.Minimum, c.number)
				case "max", "lte":
					lower(&o.Maximum, c.number)
				case "gt":
					raise(&o.ExclusiveMinimum, c.number)
				case "lt":
					lower(&o.ExclusiveMaximum, c.number)
				}
			}
		case "oneof":
			o.Enum = slices.Clone(c.options)
		case "email":
			o.Format = "email"
		case "url":
			o.Format = "uri"
		case "uuid":
			o.Format = "uuid"
		case "ipv4":
			o.Format = "ipv4"
		case "ipv6":
			o.Format = "ipv6"
		case "hostname":
			o.Format = "hostname"
		case "datetime":
			if r.arg == "RFC3339" {
				o.Format = "date-time"
			}
		case "regexp":
			o.Pattern = r.arg
		case "ulid":
			if o.Pattern == "" {
				o.Pattern = `^[0-7][0-9A-HJKMNP-TV-Za-hjkmnp-tv-z]{25}$`
			}
		case "digits":
			if o.Pattern == "" {
				o.Pattern = "^[0-9]{" + strconv.Itoa(c.length) + "}$"
			}
		case "base64":
			o.ContentEncoding = "base64"
		case "json":
			o.ContentMediaType = "application/json"
		case "multipleof":
			if base == durationT || quoted {
				o.Description = strings.TrimSpace(o.Description + " Value " + c.message + ".")
			} else {
				step := c.number
				o.MultipleOf = &step
			}
		case "before", "after":
			o.Description = strings.TrimSpace(o.Description + " Value " + c.message + ".")
		case "unique":
			if o.Type != "string" {
				o.UniqueItems = true
			}
		}
	}
	if len(o.Enum) > 0 {
		o.Enum = slices.Clone(o.Enum)
		slices.Sort(o.Enum)
		o.Enum = slices.Compact(o.Enum)
	}
	return &o
}

func schemaLength(minimum, maximum **int, r compiledRule) {
	switch r.name {
	case "min", "gte":
		raise(minimum, r.length)
	case "max", "lte":
		lower(maximum, r.length)
	case "len":
		raise(minimum, r.length)
		lower(maximum, r.length)
	case "gt":
		if r.length == math.MaxInt {
			raise(minimum, r.length)
			lower(maximum, 0)
		} else {
			raise(minimum, r.length+1)
		}
	case "lt":
		if r.length == 0 {
			raise(minimum, 1)
			lower(maximum, 0)
		} else {
			lower(maximum, r.length-1)
		}
	}
}

func raise[T int | float64](bound **T, limit T) {
	if *bound == nil || **bound < limit {
		*bound = &limit
	}
}

func lower[T int | float64](bound **T, limit T) {
	if *bound == nil || **bound > limit {
		*bound = &limit
	}
}

var jsonWriters = []reflect.Type{reflect.TypeFor[json.Marshaler](), reflect.TypeFor[json.MarshalerTo]()}

// quoted reports whether JSON holds the number of f as a string, as json:",string" says,
// so that JavaScript does not round an ID above 2^53.
func (f Field) quoted() bool {
	_, options, _ := strings.Cut(f.Tag.Get("json"), ",")
	if !slices.Contains(strings.Split(options, ","), "string") {
		return false
	}
	t := indirectType(f.ValueType())
	ptr := reflect.PointerTo(t)
	return t != durationT && t.Kind() >= reflect.Int && t.Kind() <= reflect.Float64 &&
		!ptr.Implements(reflect.TypeFor[encoding.TextMarshaler]()) && !slices.ContainsFunc(jsonWriters, ptr.Implements)
}

func quotedPattern(t reflect.Type) string {
	switch k := t.Kind(); {
	case k == reflect.Float32 || k == reflect.Float64:
		return `^-?[0-9]+(\.[0-9]+)?([eE][+-]?[0-9]+)?$`
	case k >= reflect.Uint:
		return "^[0-9]+$"
	}
	return "^-?[0-9]+$"
}

// Type is the schema of any type.
func (s *Schemas) Type(t reflect.Type) *Schema {
	return s.orNull(t, s.describe(t, nil))
}

func cloneBound[T int | float64](bound *T) *T {
	if bound == nil {
		return nil
	}
	value := *bound
	return &value
}

func cloneSchema(s *Schema) *Schema {
	if s == nil {
		return nil
	}
	cp := *s
	cp.Minimum = cloneBound(s.Minimum)
	cp.Maximum = cloneBound(s.Maximum)
	cp.ExclusiveMinimum = cloneBound(s.ExclusiveMinimum)
	cp.ExclusiveMaximum = cloneBound(s.ExclusiveMaximum)
	cp.MultipleOf = cloneBound(s.MultipleOf)
	cp.MinLength = cloneBound(s.MinLength)
	cp.MaxLength = cloneBound(s.MaxLength)
	cp.MinItems = cloneBound(s.MinItems)
	cp.MaxItems = cloneBound(s.MaxItems)
	cp.Examples = slices.Clone(s.Examples)
	cp.Enum = slices.Clone(s.Enum)
	cp.Required = slices.Clone(s.Required)
	cp.Items = cloneSchema(s.Items)
	cp.AdditionalProperties = cloneSchema(s.AdditionalProperties)
	if s.Properties != nil {
		cp.Properties = make(map[string]*Schema, len(s.Properties))
		for k, v := range s.Properties {
			cp.Properties[k] = cloneSchema(v)
		}
	}
	if s.Defs != nil {
		cp.Defs = make(map[string]*Schema, len(s.Defs))
		for k, v := range s.Defs {
			cp.Defs[k] = cloneSchema(v)
		}
	}
	if s.OneOf != nil {
		cp.OneOf = make([]*Schema, len(s.OneOf))
		for i, v := range s.OneOf {
			cp.OneOf[i] = cloneSchema(v)
		}
	}
	return &cp
}

func (s *Schemas) describe(t reflect.Type, pathTypes []reflect.Type) *Schema {
	if slices.Contains(pathTypes, t) {
		return &Schema{}
	}
	if known, exists := s.s.types[t]; exists {
		return cloneSchema(known.schema)
	}
	if elem, ok := sometimesElem(t); ok {
		return s.describe(elem, append(pathTypes, t))
	}
	ptr := reflect.PointerTo(t)
	switch k := t.Kind(); {
	case t == durationT:
		return &Schema{
			Type:    "string",
			Pattern: `^-?([0-9]+(\.[0-9]+)?(ns|us|µs|μs|ms|s|m|h))+$`,
			Example: "1m30s",
		}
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
	case (k == reflect.Slice || k == reflect.Array) && t.Elem().Kind() == reflect.Uint8 && t.Elem().PkgPath() == "":
		return &Schema{Type: "string", Format: "byte"}
	case k == reflect.Slice || k == reflect.Array:
		return &Schema{Type: "array", Items: s.orNull(t.Elem(), s.describe(t.Elem(), append(pathTypes, t)))}
	case k == reflect.Map:
		return &Schema{Type: "object", AdditionalProperties: s.orNull(t.Elem(), s.describe(t.Elem(), append(pathTypes, t)))}
	case k != reflect.Struct:
		return &Schema{}
	case t.Name() == "":
		return s.object(t, append(pathTypes, t))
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

func (s *Schemas) object(t reflect.Type, pathTypes []reflect.Type) *Schema {
	o := &Schema{Type: "object", Properties: map[string]*Schema{}}
	required := map[string]bool{}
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
			rules := readRules(f.Tag)
			field := Field{Name: name, Type: f.Type, Tag: f.Tag, rules: rules}
			o.Properties[name] = s.field(field, pathTypes)
			opts := strings.Split(options, ",")
			always := !slices.Contains(opts, "omitempty") && !slices.Contains(opts, "omitzero")
			if always {
				o.Properties[name] = s.orNull(f.Type, o.Properties[name])
			}
			required[name] = !field.Sometimes() && (slices.ContainsFunc(rules, func(r rule) bool { return r.name == "required" }) || always)
		}
	}
	walk(t)
	for _, name := range slices.Sorted(maps.Keys(required)) {
		if required[name] {
			o.Required = append(o.Required, name)
		}
	}
	return o
}

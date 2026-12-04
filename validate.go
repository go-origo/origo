package gowuwu

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"net/mail"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

var builtinRules = map[string]struct{}{
	"required": {}, "omitempty": {}, "min": {}, "max": {}, "len": {},
	"gt": {}, "gte": {}, "lt": {}, "lte": {}, "oneof": {},
	"email": {}, "url": {}, "uuid": {}, "alpha": {}, "alphanum": {},
	"numeric": {}, "ascii": {}, "startswith": {}, "endswith": {}, "contains": {},
}

var (
	uuidRule     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	alphaRule    = regexp.MustCompile(`^[a-zA-Z]+$`)
	alphanumRule = regexp.MustCompile(`^[a-zA-Z0-9]+$`)
	numericRule  = regexp.MustCompile(`^[0-9]+$`)
)

func readRules(tag reflect.StructTag) []rule {
	var rules []rule
	if value := tag.Get("validate"); value != "" {
		for part := range strings.SplitSeq(value, ",") {
			name, arg, _ := strings.Cut(part, "=")
			rules = append(rules, rule{name, arg})
		}
	}
	return rules
}

// customRule is made by Rule.
type customRule struct {
	t     reflect.Type
	check func(v any, arg string) error
}

type compiledRule struct {
	rule
	deref    int
	number   float64
	length   int
	duration time.Duration
	options  []string
	custom   func(any, string) error
	message  string
}

func indirectType(t reflect.Type) reflect.Type {
	var seen []reflect.Type
	for t.Kind() == reflect.Pointer && !slices.Contains(seen, t) {
		seen = append(seen, t)
		t = t.Elem()
	}
	return t
}

func compileRule(r rule, t reflect.Type, rules map[string]customRule) (compiledRule, error) {
	out := compiledRule{rule: r}
	base := indirectType(t)
	for at := t; at != base; at = at.Elem() {
		out.deref++
	}
	switch r.name {
	case "required", "omitempty":
		if r.arg != "" {
			return out, fmt.Errorf("%s takes no argument", r.name)
		}
	case "min", "max", "len", "gt", "gte", "lt", "lte":
		var err error
		unit := ""
		switch kind := sized(base); {
		case kind == "length" || kind == "items":
			out.length, err = strconv.Atoi(r.arg)
			if err != nil && (r.name == "min" || r.name == "max") {
				// Phase 1 accepted whole-valued float literals for these two rules.
				if n, parseErr := strconv.ParseFloat(r.arg, 64); parseErr == nil &&
					n >= 0 && n < float64(math.MaxInt) && math.Trunc(n) == n {
					out.length, err = int(n), nil
				}
			}
			if err != nil || out.length < 0 {
				return out, fmt.Errorf("%s needs a nonnegative integer length", r.name)
			}
			unit = " items"
			if kind == "length" {
				unit = " characters"
			}
		case r.name == "len" || kind == "":
			return out, fmt.Errorf("%s cannot be used with %v", r.name, t)
		case base == durationT:
			out.duration, err = time.ParseDuration(r.arg)
			if err != nil {
				return out, fmt.Errorf("%s needs a Go duration: %w", r.name, err)
			}
		default:
			out.number, err = strconv.ParseFloat(r.arg, 64)
			if err != nil || math.IsNaN(out.number) || math.IsInf(out.number, 0) {
				return out, fmt.Errorf("%s needs a finite number", r.name)
			}
		}
		prefix := map[string]string{
			"min": "must be at least ", "gte": "must be at least ",
			"max": "must be at most ", "lte": "must be at most ",
			"len": "must be exactly ", "gt": "must be greater than ", "lt": "must be less than ",
		}
		out.message = prefix[r.name] + r.arg + unit
	case "oneof", "email", "url", "uuid", "alpha", "alphanum", "numeric", "ascii", "startswith", "endswith", "contains":
		if base.Kind() != reflect.String {
			return out, fmt.Errorf("%s needs a string field", r.name)
		}
		switch r.name {
		case "oneof":
			out.options = strings.Fields(r.arg)
			if len(out.options) == 0 {
				return out, fmt.Errorf("oneof needs a space-separated list of options")
			}
			out.message = "must be one of " + strings.Join(out.options, ", ")
		case "startswith", "endswith", "contains":
			if r.arg == "" {
				return out, fmt.Errorf("%s needs a string argument", r.name)
			}
			prefix := map[string]string{"startswith": "must start with ", "endswith": "must end with ", "contains": "must contain "}
			out.message = prefix[r.name] + strconv.Quote(r.arg)
		default:
			if r.arg != "" {
				return out, fmt.Errorf("%s takes no argument", r.name)
			}
			message := map[string]string{
				"email": "must be a valid email address", "url": "must be a valid URL", "uuid": "must be a valid UUID",
				"alpha": "must contain only letters", "alphanum": "must contain only letters and digits",
				"numeric": "must contain only digits", "ascii": "must contain only ASCII characters",
			}
			out.message = message[r.name]
		}
	default:
		c, ok := rules[r.name]
		if !ok {
			return out, fmt.Errorf("unknown rule %q", r.name)
		}
		switch c.t {
		case t:
			out.deref = 0
		case base:
		default:
			return out, fmt.Errorf("the rule %q is for %v, not %v", r.name, c.t, t)
		}
		out.custom = c.check
	}
	return out, nil
}

func sized(t reflect.Type) string {
	switch k := t.Kind(); {
	case k == reflect.String:
		return "length"
	case k == reflect.Slice || k == reflect.Array:
		return "items"
	case k >= reflect.Int && k <= reflect.Uintptr || k == reflect.Float32 || k == reflect.Float64:
		return "number"
	}
	return ""
}

func within[T cmp.Ordered](name string, value, limit T) bool {
	switch name {
	case "min", "gte":
		return value >= limit
	case "max", "lte":
		return value <= limit
	case "gt":
		return value > limit
	case "lt":
		return value < limit
	default:
		return value == limit
	}
}

func (r compiledRule) matches(v reflect.Value) bool {
	switch r.name {
	case "min", "max", "len", "gt", "gte", "lt", "lte":
		switch {
		case v.Type() == durationT:
			return within(r.name, time.Duration(v.Int()), r.duration)
		case v.Kind() == reflect.String:
			return within(r.name, utf8.RuneCountInString(v.String()), r.length)
		case v.Kind() == reflect.Slice || v.Kind() == reflect.Array:
			return within(r.name, v.Len(), r.length)
		case v.CanInt():
			return within(r.name, float64(v.Int()), r.number)
		case v.CanUint():
			return within(r.name, float64(v.Uint()), r.number)
		default:
			return within(r.name, v.Float(), r.number)
		}
	}
	s := v.String()
	switch r.name {
	case "oneof":
		return slices.Contains(r.options, s)
	case "email":
		address, err := mail.ParseAddress(s)
		return err == nil && address.Address == s
	case "url":
		u, err := url.Parse(s)
		return err == nil && u.IsAbs() && (u.Host != "" || u.Opaque != "" || u.Path != "") &&
			((u.Scheme != "http" && u.Scheme != "https") || u.Hostname() != "")
	case "uuid":
		return uuidRule.MatchString(s)
	case "alpha":
		return alphaRule.MatchString(s)
	case "alphanum":
		return alphanumRule.MatchString(s)
	case "numeric":
		return numericRule.MatchString(s)
	case "ascii":
		return !strings.ContainsFunc(s, func(r rune) bool { return r > 127 })
	case "startswith":
		return strings.HasPrefix(s, r.arg)
	case "endswith":
		return strings.HasSuffix(s, r.arg)
	case "contains":
		return strings.Contains(s, r.arg)
	}
	return false
}

type fieldValidation struct {
	name      string
	index     []int
	singleIdx int
	rules     []compiledRule
	nested    *valueValidation
}

type valueValidation struct {
	fields []fieldValidation
	elem   *valueValidation
}

func (s *shared) compileFieldValidation(t reflect.Type, f Field, seen map[reflect.Type]*valueValidation) (fieldValidation, error) {
	v := fieldValidation{name: f.Name, index: f.index, singleIdx: f.singleIdx}
	for _, r := range f.rules {
		c, err := compileRule(r, f.Type, s.rules)
		if err != nil {
			return v, fmt.Errorf("%v.%s: %w", t, f.Name, err)
		}
		v.rules = append(v.rules, c)
	}
	var err error
	v.nested, err = s.compileValueValidation(f.Type, seen)
	return v, err
}

func (s *shared) compileValueValidation(t reflect.Type, seen map[reflect.Type]*valueValidation) (*valueValidation, error) {
	if v, ok := seen[t]; ok {
		return v, nil
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Struct:
	default:
		return nil, nil
	}
	v := &valueValidation{}
	seen[t] = v
	if t.Kind() != reflect.Struct {
		var err error
		v.elem, err = s.compileValueValidation(t.Elem(), seen)
		if v.elem == nil {
			seen[t] = nil
			return nil, err
		}
		return v, err
	}
	var err error
	v.fields, err = s.compileStructValidation(t, nil, seen)
	if len(v.fields) == 0 {
		seen[t] = nil
		return nil, err
	}
	return v, err
}

func (s *shared) compileStructValidation(t reflect.Type, at []int, seen map[reflect.Type]*valueValidation) ([]fieldValidation, error) {
	var fields []fieldValidation
	for sf := range t.Fields() {
		name, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		index := append(slices.Clone(at), sf.Index...)
		if sf.Anonymous && name == "" && sf.Type.Kind() == reflect.Struct {
			embedded, err := s.compileStructValidation(sf.Type, index, seen)
			if err != nil {
				return nil, err
			}
			fields = append(fields, embedded...)
			continue
		}
		if !sf.IsExported() {
			continue
		}
		if name == "" {
			name = sf.Name
		}
		f := Field{Name: name, Type: sf.Type, index: index, singleIdx: singleIndex(index), rules: readRules(sf.Tag)}
		v, err := s.compileFieldValidation(t, f, seen)
		if err != nil {
			return nil, err
		}
		if len(v.rules) != 0 || v.nested != nil {
			fields = append(fields, v)
		}
	}
	return fields, nil
}

type pathSeg struct {
	field string
	index int // >= 0 formats as [index]; < 0 formats field (with leading dot when non-root)
}

func formatPath(path []pathSeg) string {
	if len(path) == 1 && path[0].index < 0 {
		return path[0].field
	}
	var b strings.Builder
	for i, seg := range path {
		if seg.index >= 0 {
			b.WriteByte('[')
			b.WriteString(strconv.Itoa(seg.index))
			b.WriteByte(']')
			continue
		}
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(seg.field)
	}
	return b.String()
}

func (p inputChannel) validate(v reflect.Value) error {
	var bad []FieldError
	var active map[validationVisit]bool
	var pathBuf [8]pathSeg
	for _, f := range p.validation {
		pathBuf[0] = pathSeg{field: f.name, index: -1}
		f.check(v, pathBuf[:1], &bad, &active)
	}
	return ValidationErrors(bad...)
}

func (f fieldValidation) check(v reflect.Value, path []pathSeg, bad *[]FieldError, active *map[validationVisit]bool) {
	v = fieldAt(v, f.singleIdx, f.index)
	for _, r := range f.rules {
		switch r.name {
		case "required":
			if v.IsZero() {
				*bad = append(*bad, FieldError{formatPath(path), "is required"})
				return
			}
		case "omitempty":
			if v.IsZero() {
				return
			}
		default:
			value := v
			for range r.deref {
				value = value.Elem()
				if !value.IsValid() {
					break
				}
			}
			if !value.IsValid() || value.Kind() == reflect.Pointer && value.IsNil() {
				continue
			}
			if r.custom != nil {
				if err := r.custom(value.Interface(), r.arg); err != nil {
					*bad = append(*bad, FieldError{formatPath(path), err.Error()})
					return
				}
			} else if !r.matches(value) {
				*bad = append(*bad, FieldError{formatPath(path), r.message})
				return
			}
		}
	}
	if f.nested != nil {
		f.nested.check(v, path, bad, active)
	}
}

type validationVisit struct {
	plan *valueValidation
	ptr  uintptr
	len  int
}

func (p *valueValidation) check(v reflect.Value, path []pathSeg, bad *[]FieldError, active *map[validationVisit]bool) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Slice:
		if v.IsNil() {
			return
		}
		visit := validationVisit{plan: p, ptr: v.Pointer()}
		if v.Kind() == reflect.Slice {
			visit.len = v.Len()
		}
		if (*active)[visit] {
			return
		}
		if *active == nil {
			*active = map[validationVisit]bool{}
		}
		(*active)[visit] = true
		p.checkChildren(v, path, bad, active)
		delete(*active, visit)
	default:
		p.checkChildren(v, path, bad, active)
	}
}

func (p *valueValidation) checkChildren(v reflect.Value, path []pathSeg, bad *[]FieldError, active *map[validationVisit]bool) {
	switch v.Kind() {
	case reflect.Pointer:
		p.elem.check(v.Elem(), path, bad, active)
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			p.elem.check(v.Index(i), append(path, pathSeg{index: i}), bad, active)
		}
	case reflect.Struct:
		for _, f := range p.fields {
			f.check(v, append(path, pathSeg{field: f.name, index: -1}), bad, active)
		}
	}
}

func (p inputChannel) validateHook(ctx context.Context, in inValidator) error {
	err := in.Validate(ctx)
	if err == nil {
		return nil
	}
	var bad []FieldError
	if !collectFieldErrors(err, &bad) || len(bad) == 0 {
		return err
	}
	for i, field := range bad {
		for end := len(field.Field); end > 0; end = strings.LastIndexAny(field.Field[:end], ".[") {
			if shown := p.shown[field.Field[:end]]; shown != "" {
				bad[i].Field = shown + field.Field[end:]
				break
			}
		}
	}
	return ValidationErrors(bad...)
}

func collectFieldErrors(err error, bad *[]FieldError) bool {
	switch e := err.(type) {
	case FieldError:
		*bad = append(*bad, e)
	case *FieldError:
		if e == nil {
			return false
		}
		*bad = append(*bad, *e)
	case *Error:
		if e == nil || !e.builtin || e.Category != CategoryInvalid || e.Code != "invalid_input" || len(e.Fields) == 0 {
			return false
		}
		*bad = append(*bad, e.Fields...)
	case interface{ Unwrap() []error }:
		for _, child := range e.Unwrap() {
			if child != nil && !collectFieldErrors(child, bad) {
				return false
			}
		}
	case interface{ Unwrap() error }:
		return collectFieldErrors(e.Unwrap(), bad)
	default:
		return false
	}
	return true
}

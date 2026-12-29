package core

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/go-origo/origo/internal/channel"
)

type fieldValidation struct {
	name      string
	index     []int
	singleIdx int
	rules     []compiledRule
	nested    *valueValidation
	sometimes bool // a core.Sometimes: validate Value only when Present
}

type valueValidation struct {
	fields   []fieldValidation
	elem     *valueValidation
	mayCycle bool
	building bool
}

func (s *shared) compileFieldValidation(t reflect.Type, f Field, seen map[reflect.Type]*valueValidation) (fieldValidation, error) {
	v := fieldValidation{name: f.Name, index: f.index, singleIdx: f.singleIdx}
	if elem, ok := sometimesElem(f.Type); ok {
		v.sometimes = true
		f.Type = elem
	}
	for _, r := range f.rules {
		c, err := compileRuleWithParent(t, f, r, s.rules)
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
		if v != nil && v.building {
			v.mayCycle = true
		}
		return v, nil
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map, reflect.Struct:
	default:
		return nil, nil
	}
	v := &valueValidation{building: true}
	seen[t] = v
	if t.Kind() != reflect.Struct {
		var err error
		v.elem, err = s.compileValueValidation(t.Elem(), seen)
		v.building = false
		if v.elem == nil {
			seen[t] = nil
			return nil, err
		}
		if t.Kind() == reflect.Pointer || t.Kind() == reflect.Map || v.elem.mayCycle {
			v.mayCycle = true
		}
		return v, err
	}
	var structMayCycle bool
	var err error
	v.fields, structMayCycle, err = s.compileStructValidation(t, t, nil, seen)
	v.building = false
	if len(v.fields) == 0 {
		seen[t] = nil
		return nil, err
	}
	if structMayCycle {
		v.mayCycle = true
	}
	return v, err
}

func (s *shared) compileStructValidation(root, t reflect.Type, at []int, seen map[reflect.Type]*valueValidation) ([]fieldValidation, bool, error) {
	var fields []fieldValidation
	mayCycle := false
	for sf := range t.Fields() {
		name, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		index := append(slices.Clone(at), sf.Index...)
		if sf.Anonymous && name == "" && sf.Type.Kind() == reflect.Struct {
			embedded, embCycle, err := s.compileStructValidation(root, sf.Type, index, seen)
			if err != nil {
				return nil, false, err
			}
			if embCycle {
				mayCycle = true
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
		v, err := s.compileFieldValidation(root, f, seen)
		if err != nil {
			return nil, false, err
		}
		if v.nested != nil && v.nested.mayCycle {
			mayCycle = true
		}
		if len(v.rules) != 0 || v.nested != nil {
			fields = append(fields, v)
		}
	}
	return fields, mayCycle, nil
}

type pathSeg struct {
	field  string
	index  int // >= 0 formats as [index]; < 0 formats field (with leading dot when non-root)
	mapKey bool
}

func formatPath(path []pathSeg) string {
	if len(path) == 1 && path[0].index < 0 && !path[0].mapKey {
		return path[0].field
	}
	var b strings.Builder
	for i, seg := range path {
		if seg.mapKey {
			b.WriteByte('[')
			if seg.field == "" || strings.ContainsAny(seg.field, ".[]\"\\") {
				b.WriteString(strconv.Quote(seg.field))
			} else {
				b.WriteString(seg.field)
			}
			b.WriteByte(']')
			continue
		}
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

const (
	maxValidationErrors = 64
	maxValidationDepth  = 64
)

type validationState struct {
	zeroInput *inputPlan
	bad       []FieldError
	active    map[validationVisit]struct{}
	passed    map[validationVisit]struct{}
}

func (p *inputChannel) validate(v reflect.Value, origin *Info) error {
	if len(p.validation) == 0 {
		return nil
	}
	var state validationState
	p.check(v, &state)
	return validationErrors(origin, state.bad...)
}

func (p *inputChannel) check(v reflect.Value, state *validationState) {
	if len(p.validation) == 0 {
		return
	}
	if !p.hasNested {
		var pathBuf [1]pathSeg
		for i := range p.validation {
			if len(state.bad) >= maxValidationErrors {
				break
			}
			f := &p.validation[i]
			pathBuf[0] = pathSeg{field: f.name, index: -1}
			f.check(v, pathBuf[:1], 0, state)
		}
		return
	}
	var pathBuf [8]pathSeg
	for i := range p.validation {
		if len(state.bad) >= maxValidationErrors {
			break
		}
		f := &p.validation[i]
		pathBuf[0] = pathSeg{field: f.name, index: -1}
		f.check(v, pathBuf[:1], 0, state)
	}
}

func isZeroValue(v reflect.Value) bool {
	switch k := v.Kind(); {
	case k == reflect.String:
		return v.Len() == 0
	case k >= reflect.Int && k <= reflect.Int64:
		return v.Int() == 0
	case k >= reflect.Uint && k <= reflect.Uintptr:
		return v.Uint() == 0
	case k == reflect.Bool:
		return !v.Bool()
	case k == reflect.Float32 || k == reflect.Float64:
		return v.Float() == 0
	case k == reflect.Pointer:
		return v.IsNil()
	default:
		return v.IsZero()
	}
}

func (f *fieldValidation) check(v reflect.Value, path []pathSeg, depth int, state *validationState) {
	if len(state.bad) >= maxValidationErrors {
		return
	}
	parent := v
	v = fieldAt(v, f.singleIdx, f.index)
	if f.sometimes {
		if !v.Field(sometimesPresent).Bool() {
			return
		}
		v = v.Field(sometimesValue)
	}
	isPtr := v.Kind() == reflect.Pointer
	for i := range f.rules {
		r := &f.rules[i]
		switch r.op {
		case opRequired:
			if isZeroValue(v) {
				state.bad = append(state.bad, FieldError{formatPath(path), "is required"})
				return
			}
		case opOmitempty:
			if isZeroValue(v) {
				return
			}
		case opCustom:
			if state.zeroInput != nil {
				continue
			}
			value := v
			if r.deref != 0 || isPtr {
				var ok bool
				value, ok = derefValue(v, r.deref)
				if !ok {
					continue
				}
			}
			if err := r.custom(value.Interface(), r.arg); err != nil {
				state.bad = append(state.bad, FieldError{formatPath(path), err.Error()})
				return
			}
		case opCrossField:
			value := v
			if r.deref != 0 || isPtr {
				var ok bool
				value, ok = derefValue(v, r.deref)
				if !ok {
					continue
				}
			}
			if p := state.zeroInput; p != nil && depth == 0 && slices.ContainsFunc(p.resolvers, func(binding inputResolver) bool {
				index := binding.field.index
				return len(r.otherIndex) >= len(index) && slices.Equal(r.otherIndex[:len(index)], index)
			}) {
				continue
			}
			otherVal := fieldAt(parent, r.otherSingleIdx, r.otherIndex)
			if r.otherDeref != 0 || otherVal.Kind() == reflect.Pointer {
				var ok bool
				otherVal, ok = derefValue(otherVal, r.otherDeref)
				if !ok {
					continue
				}
			}
			if !r.matchesCrossField(value, otherVal) {
				state.bad = append(state.bad, FieldError{formatPath(path), r.message})
				return
			}
		default:
			value := v
			if r.deref != 0 || isPtr {
				var ok bool
				value, ok = derefValue(v, r.deref)
				if !ok {
					continue
				}
			}
			if !r.matches(value) {
				state.bad = append(state.bad, FieldError{formatPath(path), r.message})
				return
			}
		}
	}
	if f.nested != nil {
		f.nested.check(v, path, depth, state)
	}
}

type validationVisit struct {
	typ   reflect.Type
	ptr   uintptr
	len   int
	depth int
}

func (p *valueValidation) check(v reflect.Value, path []pathSeg, depth int, state *validationState) {
	if len(state.bad) >= maxValidationErrors {
		return
	}
	if depth >= maxValidationDepth {
		state.bad = append(state.bad, FieldError{formatPath(path), "exceeds maximum validation depth"})
		return
	}
	if !p.mayCycle {
		p.checkChildren(v, path, depth+1, state)
		return
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map:
		if v.IsNil() {
			return
		}
		visit := validationVisit{typ: v.Type(), ptr: v.Pointer()}
		if v.Kind() == reflect.Slice {
			visit.len = v.Len()
		}
		if _, active := state.active[visit]; active {
			return
		}
		// A pass at one depth does not establish that the node fits at a deeper path.
		memo := visit
		memo.depth = depth
		if _, passed := state.passed[memo]; passed {
			return
		}
		if state.active == nil {
			state.active = make(map[validationVisit]struct{})
		}
		state.active[visit] = struct{}{}
		before := len(state.bad)
		p.checkChildren(v, path, depth+1, state)
		delete(state.active, visit)
		if len(state.bad) == before {
			if state.passed == nil {
				state.passed = make(map[validationVisit]struct{})
			}
			state.passed[memo] = struct{}{}
		}
	default:
		p.checkChildren(v, path, depth+1, state)
	}
}

func (p *valueValidation) checkChildren(v reflect.Value, path []pathSeg, depth int, state *validationState) {
	switch v.Kind() {
	case reflect.Pointer:
		p.elem.check(v.Elem(), path, depth, state)
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			if len(state.bad) >= maxValidationErrors {
				break
			}
			p.elem.check(v.Index(i), append(path, pathSeg{index: i}), depth, state)
		}
	case reflect.Map:
		for _, entry := range sortedValidationEntries(v) {
			if len(state.bad) >= maxValidationErrors {
				break
			}
			p.elem.check(entry.value, append(path, pathSeg{field: entry.name, index: -1, mapKey: true}), depth, state)
		}
	case reflect.Struct:
		for i := range p.fields {
			if len(state.bad) >= maxValidationErrors {
				break
			}
			f := &p.fields[i]
			f.check(v, append(path, pathSeg{field: f.name, index: -1}), depth, state)
		}
	}
}

type validationEntry struct {
	name, order string
	value       reflect.Value
}

func sortedValidationEntries(v reflect.Value) []validationEntry {
	entries := make([]validationEntry, 0, v.Len())
	for key, value := range v.Seq2() {
		entry := validationEntry{value: value}
		if key.Kind() == reflect.String {
			entry.name = key.String()
		} else {
			k := key.Interface()
			entry.name = fmt.Sprint(k)
			entry.order = fmt.Sprintf("%T:%#v", k, k)
		}
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(a, b validationEntry) int {
		if order := strings.Compare(a.name, b.name); order != 0 {
			return order
		}
		return strings.Compare(a.order, b.order)
	})
	return entries
}

func (p *inputChannel) validateHook(ctx context.Context, in inValidator, origin *Info) error {
	err := in.Validate(ctx)
	if err == nil {
		return nil
	}
	var bad []FieldError
	if !collectFieldErrors(err, &bad, origin) || len(bad) == 0 {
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
	return validationErrors(origin, bad...)
}

func collectFieldErrors(err error, bad *[]FieldError, origin *Info) bool {
	switch e := err.(type) {
	case FieldError:
		*bad = append(*bad, e)
	case *FieldError:
		if e == nil {
			return false
		}
		*bad = append(*bad, *e)
	case *Error:
		if e == nil || !e.builtin || e.Category != CategoryInvalid || e.Code != "invalid_input" || len(e.Fields) == 0 || e.origin != nil && e.origin != origin {
			return false
		}
		*bad = append(*bad, e.Fields...)
	case interface{ Unwrap() []error }:
		for _, child := range e.Unwrap() {
			if child != nil && !collectFieldErrors(child, bad, origin) {
				return false
			}
		}
	case interface{ Unwrap() error }:
		return collectFieldErrors(e.Unwrap(), bad, origin)
	default:
		return false
	}
	return true
}

// CheckValue checks v, a struct or a pointer to one, against the validate tags of its type,
// for a first-party module that receives data no command takes, such as what a model answers.
// It compiles the rules each time.
func (b *Built) CheckValue(_ channel.Key, v any) error {
	rv := reflect.Indirect(reflect.ValueOf(v))
	if rv.Kind() != reflect.Struct {
		return fmt.Errorf("origo: CheckValue of a %T, not a struct", v)
	}
	fields, _, err := b.s.compileStructValidation(rv.Type(), rv.Type(), nil, map[reflect.Type]*valueValidation{})
	if err != nil {
		return err
	}
	return (&inputChannel{validation: fields}).validate(rv, nil)
}

package core

import (
	"bytes"
	"context"
	"encoding"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

type inputSlot[I any] struct {
	val I
	rv  reflect.Value
	ptr any
}

func getInputSlot[I any](ap *atomic.Pointer[sync.Pool]) (*sync.Pool, *inputSlot[I]) {
	p := ap.Load()
	if p == nil {
		fresh := &sync.Pool{}
		if ap.CompareAndSwap(nil, fresh) {
			p = fresh
		} else {
			p = ap.Load()
		}
	}
	if raw := p.Get(); raw != nil {
		return p, raw.(*inputSlot[I])
	}
	s := new(inputSlot[I])
	s.rv = reflect.ValueOf(&s.val).Elem()
	s.ptr = &s.val
	return p, s
}

func (c *call) fill(ctx context.Context, in any, plan *inputPlan) error {
	return fillInput(ctx, c.src, c, in, plan)
}

// fillInput resolves dependencies before decoding and restores them after
// InTransform. The direct path has no middleware or resolvers, so c is nil.
func fillInput(ctx context.Context, src source, c *call, in any, plan *inputPlan) error {
	if plan.isEmpty {
		return nil
	}
	return fillInputValue(ctx, src, c, in, reflect.ValueOf(in).Elem(), plan)
}

func fillInputValue(ctx context.Context, src source, c *call, in any, v reflect.Value, plan *inputPlan) error {
	ch := plan.channel(src.channel)
	var singleResolved resolvedValue
	var inlineResolved [4]resolvedValue
	var resolved []resolvedValue
	nResolved := len(plan.resolvers)
	switch {
	case nResolved == 1:
		val, err := c.resolve(ctx, plan.resolvers[0].resolver)
		if err != nil {
			return err
		}
		singleResolved = val
	case nResolved > 1:
		if nResolved <= len(inlineResolved) {
			resolved = inlineResolved[:nResolved]
		} else {
			resolved = make([]resolvedValue, nResolved)
		}
		for i, binding := range plan.resolvers {
			val, err := c.resolve(ctx, binding.resolver)
			if err != nil {
				return err
			}
			resolved[i] = val
		}
	}
	if (!src.isCall && !src.own.IsValid() && len(ch.sources) == 0) || (src.isCall && plan.onlyExt) {
		if nResolved == 1 {
			f := plan.resolvers[0].field
			writeResolvedValue(fieldAt(v, f.singleIdx, f.index), singleResolved)
		} else if nResolved > 1 {
			writeResolvedValues(v, plan.resolvers, resolved)
		}
	} else {
		if src.isCall || src.own.IsValid() {
			var copies []fieldCopy
			if c != nil && c.view != nil {
				copies = c.view.copies[plan.typ]
			}
			src.fromCall(ctx, v, copies)
		} else if src.directBody && plan.directJSON && src.req.ReadBody != nil {
			if err := src.decodeDirectJSON(v, in, ch.sources, plan); err != nil {
				return err
			}
		} else if err := src.decode(v, ch.sources); err != nil {
			return err
		}
		if nResolved == 1 {
			f := plan.resolvers[0].field
			writeResolvedValue(fieldAt(v, f.singleIdx, f.index), singleResolved)
		} else if nResolved > 1 {
			writeResolvedValues(v, plan.resolvers, resolved)
		}
	}
	if plan.hasInTransform {
		if err := in.(inTransformer).InTransform(ctx); err != nil {
			return err
		}
		if nResolved == 1 {
			f := plan.resolvers[0].field
			writeResolvedValue(fieldAt(v, f.singleIdx, f.index), singleResolved)
		} else if nResolved > 1 {
			writeResolvedValues(v, plan.resolvers, resolved)
		}
	}
	if err := ch.validate(v, src.origin); err != nil {
		return err
	}
	if plan.hasValidate {
		return ch.validateHook(ctx, in.(inValidator), src.origin)
	}
	return nil
}

func (src *source) decodeDirectJSON(v reflect.Value, in any, fields []fieldSource, plan *inputPlan) error {
	data, err := src.req.ReadBody()
	if err != nil {
		if bad, ok := errors.AsType[*Error](err); ok && bad != nil && bad.builtin {
			return err
		}
		return &readError{err}
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] != '{' {
		return invalidJSONObject()
	}
	var unmarshalErr error
	if plan.noDuration {
		unmarshalErr = channel.UnmarshalJSONStrictPlain(trimmed, in)
	} else {
		unmarshalErr = channel.UnmarshalJSONStrict(trimmed, in)
	}
	if unmarshalErr != nil {
		v.SetZero()
		read, readErr := ReadJSONSet(channel.Key{}, trimmed, plan.fieldSet)
		if readErr != nil {
			if bad, ok := errors.AsType[*Error](readErr); ok && bad != nil && bad.builtin {
				return readErr
			}
			return &readError{readErr}
		}
		fallback := *src
		fallback.req.Read = read
		return fallback.decode(v, fields)
	}
	return nil
}

func writeResolvedValue(dst reflect.Value, val resolvedValue) {
	switch val.kind {
	case resolvedString:
		dst.SetString(val.str)
	case resolvedInt:
		dst.SetInt(val.i64)
	case resolvedUint:
		dst.SetUint(val.u64)
	case resolvedBool:
		dst.SetBool(val.b)
	default:
		dst.Set(val.rv)
	}
}

func writeResolvedValues(v reflect.Value, bindings []inputResolver, values []resolvedValue) {
	for i, binding := range bindings {
		f := binding.field
		writeResolvedValue(fieldAt(v, f.singleIdx, f.index), values[i])
	}
}

func outsideKind(kind string) bool {
	return kind == "header" || kind == "cookie" || kind == "flag"
}

func (src *source) decode(in reflect.Value, fields []fieldSource) error {
	var bad []FieldError
	for _, f := range fields {
		var raw channel.Raw
		var ok bool
		var err error
		switch {
		case f.outside != "":
			if src.req.Outside != nil {
				raw.Text, ok = src.req.Outside(f.outside, f.target)
			}
		case src.req.Read != nil:
			raw, ok, err = src.req.Read(f.target)
		}
		if err != nil {
			if bad, ok := errors.AsType[*Error](err); ok && bad != nil && bad.builtin {
				return err
			}
			return &readError{err}
		}
		if ok && len(raw.Text) > 1 && (f.outside == "header" || f.outside == "cookie") {
			bad = append(bad, FieldError{f.shown, "must have a single value"})
			continue
		}
		if ok && f.set(fieldAt(in, f.field.singleIdx, f.field.index), raw) != nil {
			bad = append(bad, FieldError{f.shown, f.want})
		}
	}
	return validationErrors(src.origin, bad...)
}

func (src *source) fromCall(ctx context.Context, in reflect.Value, copies []fieldCopy) {
	if src.own.IsValid() && in.Type() == src.own.Type() {
		in.Set(src.own)
		return
	}
	given, _ := ctx.Value(givenKey{}).(*givenInput)
	for g := given; g != nil; g = g.parent {
		if g.value.Type() == in.Type() {
			in.Set(g.value)
			break
		}
	}
	if src.own.IsValid() {
		for _, pair := range copies {
			fieldAt(in, pair.dst.singleIdx, pair.dst.index).Set(fieldAt(src.own, pair.src.singleIdx, pair.src.index))
		}
	}
}

type givenKey struct{}

type givenInput struct {
	value  reflect.Value
	parent *givenInput
}

// WithInput supplies middleware or resolver input for the next Call.
func WithInput[I any](ctx context.Context, in I) context.Context {
	parent, _ := ctx.Value(givenKey{}).(*givenInput)
	return context.WithValue(ctx, givenKey{}, &givenInput{value: reflect.ValueOf(&in).Elem(), parent: parent})
}

func (f fieldSource) set(v reflect.Value, raw channel.Raw) error {
	if raw.Value.IsValid() {
		if raw.Value.Type() != v.Type() {
			return fmt.Errorf("decoded %v, want %v", raw.Value.Type(), v.Type())
		}
		v.Set(raw.Value)
		return nil
	}
	if raw.JSON != nil {
		// json:",string" writes the number as a string. A plain number is read too.
		if f.quoted && len(raw.JSON) > 0 && raw.JSON[0] == '"' {
			return channel.UnmarshalJSON(raw.JSON, v.Addr().Interface(), json.StringifyNumbers(true))
		}
		return channel.UnmarshalJSONStrict(raw.JSON, v.Addr().Interface())
	}
	if raw.HasSingle {
		if f.setSingle == nil {
			return errors.New("cannot be read from text")
		}
		return f.setSingle(v, raw.Single)
	}
	if len(raw.Text) == 0 {
		return errors.New("no value")
	}
	if f.setText == nil {
		return errors.New("cannot be read from text")
	}
	return f.setText(v, raw.Text)
}

type (
	textSetter   func(reflect.Value, []string) error
	singleSetter func(reflect.Value, string) error
)

func singleAsText(single singleSetter) textSetter {
	return func(v reflect.Value, text []string) error {
		return single(v, text[0])
	}
}

func compileTextSetters(t reflect.Type, path []reflect.Type) (textSetter, singleSetter) {
	if elem, ok := sometimesElem(t); ok {
		elemText, elemSingle := compileTextSetters(elem, append(path, t))
		if elemText == nil || elemSingle == nil {
			return nil, nil
		}
		text := func(v reflect.Value, text []string) error {
			v.Field(sometimesPresent).SetBool(true)
			return elemText(v.Field(sometimesValue), text)
		}
		single := func(v reflect.Value, s string) error {
			v.Field(sometimesPresent).SetBool(true)
			return elemSingle(v.Field(sometimesValue), s)
		}
		return text, single
	}
	switch {
	case slices.Contains(path, t):
		return nil, nil
	case reflect.PointerTo(t).Implements(textUnmarshalerT):
		single := func(v reflect.Value, s string) error {
			return v.Addr().Interface().(encoding.TextUnmarshaler).UnmarshalText([]byte(s))
		}
		return singleAsText(single), single
	case t == durationT:
		single := func(v reflect.Value, s string) error {
			d, err := time.ParseDuration(s)
			v.SetInt(int64(d))
			return err
		}
		return singleAsText(single), single
	}
	switch k := t.Kind(); {
	case k == reflect.Pointer || k == reflect.Slice:
		elemText, elemSingle := compileTextSetters(t.Elem(), append(path, t))
		if elemText == nil || elemSingle == nil {
			return nil, nil
		}
		if k == reflect.Pointer {
			text := func(v reflect.Value, text []string) error {
				v.Set(reflect.New(t.Elem()))
				return elemText(v.Elem(), text)
			}
			single := func(v reflect.Value, s string) error {
				v.Set(reflect.New(t.Elem()))
				return elemSingle(v.Elem(), s)
			}
			return text, single
		}
		single := func(v reflect.Value, s string) error {
			v.Set(reflect.MakeSlice(t, 1, 1))
			return elemSingle(v.Index(0), s)
		}
		text := func(v reflect.Value, text []string) error {
			v.Set(reflect.MakeSlice(t, len(text), len(text)))
			for i := range text {
				if err := elemSingle(v.Index(i), text[i]); err != nil {
					return err
				}
			}
			return nil
		}
		return text, single
	case k == reflect.String:
		single := func(v reflect.Value, s string) error {
			v.SetString(s)
			return nil
		}
		return singleAsText(single), single
	case k == reflect.Bool:
		single := func(v reflect.Value, s string) error {
			b, err := strconv.ParseBool(s)
			v.SetBool(b)
			return err
		}
		return singleAsText(single), single
	case k >= reflect.Int && k <= reflect.Int64:
		bits := t.Bits()
		single := func(v reflect.Value, s string) error {
			n, err := strconv.ParseInt(s, 10, bits)
			v.SetInt(n)
			return err
		}
		return singleAsText(single), single
	case k >= reflect.Uint && k <= reflect.Uintptr:
		bits := t.Bits()
		single := func(v reflect.Value, s string) error {
			n, err := strconv.ParseUint(s, 10, bits)
			v.SetUint(n)
			return err
		}
		return singleAsText(single), single
	case k == reflect.Float32 || k == reflect.Float64:
		bits := t.Bits()
		single := func(v reflect.Value, s string) error {
			n, err := strconv.ParseFloat(s, bits)
			if err != nil {
				return err
			}
			if math.IsNaN(n) || math.IsInf(n, 0) {
				return errors.New("must be a finite number")
			}
			v.SetFloat(n)
			return nil
		}
		return singleAsText(single), single
	}
	return nil, nil
}

func describe(t reflect.Type) string {
	if elem, ok := sometimesElem(t); ok {
		t = elem
	}
	t = indirectType(t)
	switch k := t.Kind(); {
	case t == durationT:
		return "a duration such as 1m30s"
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

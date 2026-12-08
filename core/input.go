package core

import (
	"bytes"
	"context"
	"encoding"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
		f.rules = readRules(sf.Tag)
		f.Required = slices.ContainsFunc(f.rules, func(r rule) bool { return r.name == "required" })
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
		return errors.Join(s.nested(top, t.Key(), seen), s.nested(top, t.Elem(), seen))
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return s.nested(top, t.Elem(), seen)
	case reflect.Struct:
	default:
		return nil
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

type source struct {
	origin     *Info
	channel    string
	req        channel.Request
	own        reflect.Value
	directBody bool
	isCall     bool
}

type inTransformer interface{ InTransform(context.Context) error }
type inValidator interface{ Validate(context.Context) error }
type cliConfirmer interface{ CLIConfirm(context.Context) string }

type inputPlan struct {
	typ            reflect.Type
	fields         []Field
	resolvers      []inputResolver
	channelArr     [7]inputChannel
	extraChannels  map[string]*inputChannel
	fieldSet       *FieldSet
	hasInTransform bool
	hasValidate    bool
	isEmpty        bool
	onlyExt        bool
	directJSON     bool
	noDuration     bool
	poolSafe       bool
}

func channelIndex(ch string) int {
	switch ch {
	case "":
		return 0
	case "http":
		return 1
	case "cli":
		return 2
	case "mcp":
		return 3
	case "cron":
		return 4
	case "ws":
		return 5
	case "grpc":
		return 6
	default:
		return -1
	}
}

var emptyInputChannel inputChannel

func (p *inputPlan) channel(ch string) *inputChannel {
	if i := channelIndex(ch); i >= 0 {
		return &p.channelArr[i]
	}
	if ic := p.extraChannels[ch]; ic != nil {
		return ic
	}
	return &emptyInputChannel
}

func (p *inputPlan) setChannel(ch string, ic inputChannel) {
	if i := channelIndex(ch); i >= 0 {
		p.channelArr[i] = ic
		return
	}
	if p.extraChannels == nil {
		p.extraChannels = map[string]*inputChannel{}
	}
	cp := ic
	p.extraChannels[ch] = &cp
}

type inputResolver struct {
	field    Field
	resolver *resolver
}

type inputChannel struct {
	hasNormal  bool
	hasNested  bool
	sources    []fieldSource
	validation []fieldValidation
	shown      map[string]string
}

type fieldSource struct {
	field           *Field
	outside, target string
	shown, want     string
	setText         textSetter
	setSingle       singleSetter
}

var (
	inTransformerT = reflect.TypeFor[inTransformer]()
	inValidatorT   = reflect.TypeFor[inValidator]()
	cliConfirmerT  = reflect.TypeFor[cliConfirmer]()
)

func (s *shared) compileInput(t reflect.Type, own bool) (*inputPlan, error) {
	info := inputInfo(t)
	ptrT := reflect.PointerTo(t)
	p := &inputPlan{
		typ:            t,
		fields:         info.fields,
		hasInTransform: ptrT.Implements(inTransformerT),
		hasValidate:    ptrT.Implements(inValidatorT),
	}
	errs := []error{info.err}
	for _, embedded := range info.embedded {
		errs = append(errs, s.onlyResolver(t, embedded))
	}
	var sources []fieldSource
	var validation []fieldValidation
	nested := map[reflect.Type]*valueValidation{}
	for i := range p.fields {
		f := &p.fields[i]
		if f.isExt {
			key := resolverKey{f.ext, f.Type}
			if r := s.resolvers[key]; r != nil {
				p.resolvers = append(p.resolvers, inputResolver{*f, r})
			} else {
				errs = append(errs, fmt.Errorf("%v: no resolver gives ext:%q of type %v", t, f.ext, f.Type))
			}
			continue
		}
		errs = append(errs, s.nested(t, f.Type, map[reflect.Type]bool{}))
		if !own && f.Name != "" && channel.IsOutside(f.Tag) {
			errs = append(errs, fmt.Errorf("%v.%s: a middleware or resolver header, cookie or flag cannot also have json", t, f.Name))
		}
		setText, setSingle := compileTextSetters(f.Type, nil)
		sources = append(sources, fieldSource{field: f, want: "must be " + describe(f.Type), setText: setText, setSingle: setSingle})
		v, err := s.compileFieldValidation(t, *f, nested)
		errs = append(errs, err)
		validation = append(validation, v)
	}
	p.setChannel("", compileInputChannel("", sources, validation, p.hasValidate))
	for _, ch := range channel.Names {
		p.setChannel(ch, compileInputChannel(ch, sources, validation, p.hasValidate))
	}
	// A typed Call can carry private or JSON-ignored state even when there are no bound fields.
	p.isEmpty = t.Kind() == reflect.Struct && t.NumField() == 0 && len(p.fields) == 0 &&
		len(p.resolvers) == 0 && !p.hasInTransform && !p.hasValidate
	p.onlyExt = t.Kind() == reflect.Struct && len(info.embedded) == 0 && t.NumField() == len(p.resolvers)
	noErrors := !slices.ContainsFunc(errs, func(err error) bool { return err != nil })
	p.directJSON = noErrors && len(p.resolvers) == 0 && len(p.fields) > 0 && isDirectJSONStruct(t)
	if p.directJSON {
		p.fieldSet = NewFieldSet(p.fields)
		p.noDuration = !containsDurationOrInterface(t, nil)
	}
	p.poolSafe = !p.isEmpty && !p.hasInTransform && !p.hasValidate &&
		!hasCustomUnmarshaler(t, nil) &&
		!ptrT.Implements(cliConfirmerT)
	return p, errors.Join(errs...)
}

func hasCustomUnmarshaler(t reflect.Type, seen map[reflect.Type]bool) bool {
	if t.Kind() == reflect.Interface {
		return true
	}
	if isUnnamedPrimitive(t) {
		return false
	}
	if seen != nil && seen[t] {
		return false
	}
	if reads(t) {
		return true
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array:
		if isUnnamedPrimitive(t.Elem()) {
			return false
		}
		if seen == nil {
			seen = map[reflect.Type]bool{}
		}
		seen[t] = true
		return hasCustomUnmarshaler(t.Elem(), seen)
	case reflect.Map:
		if isUnnamedPrimitive(t.Key()) && isUnnamedPrimitive(t.Elem()) {
			return false
		}
		if seen == nil {
			seen = map[reflect.Type]bool{}
		}
		seen[t] = true
		return hasCustomUnmarshaler(t.Key(), seen) || hasCustomUnmarshaler(t.Elem(), seen)
	case reflect.Struct:
		for f := range t.Fields() {
			if isUnnamedPrimitive(f.Type) {
				continue
			}
			if f.Type.Kind() == reflect.Interface {
				return true
			}
			if seen == nil {
				seen = map[reflect.Type]bool{}
				seen[t] = true
			}
			if hasCustomUnmarshaler(f.Type, seen) {
				return true
			}
		}
	}
	return false
}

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

func isDirectJSONStruct(t reflect.Type) bool {
	if t.Kind() != reflect.Struct || reads(t) {
		return false
	}
	return checkDirectJSONFields(t)
}

func checkDirectJSONFields(t reflect.Type) bool {
	for sf := range t.Fields() {
		ext, isExt := sf.Tag.Lookup("ext")
		name, opts, _ := strings.Cut(sf.Tag.Get("json"), ",")
		tagged := channel.Tagged(sf.Tag)
		if sf.Anonymous {
			if sf.Type.Kind() == reflect.Pointer {
				return false
			}
			if !isExt && name == "" && !tagged {
				if sf.Type.Kind() != reflect.Struct || !checkDirectJSONFields(sf.Type) {
					return false
				}
				continue
			}
		}
		if !sf.IsExported() {
			if isExt || name != "" || tagged {
				return false
			}
			continue
		}
		if isExt || ext != "" || name == "" || name == "-" || hasSpecialJSONOption(opts) {
			return false
		}
		for _, ch := range channel.Names {
			kind, _, ok := channel.Tag(sf.Tag, ch)
			if ok && (ch != "http" || kind != "body") {
				return false
			}
		}
	}
	return true
}

func hasSpecialJSONOption(opts string) bool {
	if opts == "" {
		return false
	}
	for opt := range strings.SplitSeq(opts, ",") {
		switch opt {
		case "nocase", "case:ignore", "inline", "embed", "unknown":
			return true
		}
	}
	return false
}

func compileInputChannel(ch string, sources []fieldSource, validation []fieldValidation, hasValidate bool) inputChannel {
	var out inputChannel
	for i, src := range sources {
		f := src.field
		kind, name, _ := channel.Tag(f.Tag, ch)
		src.shown = f.Name
		if name != "" && kind != "field" {
			src.shown = name
		}
		switch {
		case outsideKind(kind):
			src.outside, src.target = kind, name
			if ch == "grpc" && channel.GRPCBinaryHeader(f.Tag) && f.Type.Kind() == reflect.Slice && f.Type.Elem().Kind() == reflect.Uint8 {
				src.setText = func(v reflect.Value, text []string) error {
					v.SetBytes([]byte(text[0]))
					return nil
				}
				src.setSingle = func(v reflect.Value, s string) error {
					v.SetBytes([]byte(s))
					return nil
				}
			}
		case f.Name != "":
			out.hasNormal = true
			src.target = f.Name
		}
		if src.target != "" {
			out.sources = append(out.sources, src)
		}
		if v := validation[i]; (len(v.rules) != 0 || v.nested != nil) && (ch == "" || src.target != "") {
			v.name = src.shown
			if v.nested != nil {
				out.hasNested = true
			}
			out.validation = append(out.validation, v)
		}
		if hasValidate && f.Name != "" && src.shown != f.Name {
			if out.shown == nil {
				out.shown = map[string]string{}
			}
			out.shown[f.Name] = src.shown
		}
	}
	return out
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
		if ok && f.set(fieldAt(in, f.field.singleIdx, f.field.index), raw) != nil {
			bad = append(bad, FieldError{f.shown, f.want})
		}
	}
	return validationErrors(src.origin, bad...)
}

type fieldCopy struct{ dst, src *Field }

func compileCopies(dst, src *inputPlan) []fieldCopy {
	var copies []fieldCopy
	for i := range dst.fields {
		f := &dst.fields[i]
		for j := range src.fields {
			o := &src.fields[j]
			if f.Name != "" && f.Name == o.Name && f.Type == o.Type {
				copies = append(copies, fieldCopy{f, o})
			}
		}
	}
	return copies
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

// ReadJSON reads a JSON object with only these fields. Channels use it.
func ReadJSON(key channel.Key, data []byte, fields []Field) (func(field string) (channel.Raw, bool, error), error) {
	return ReadJSONSet(key, data, NewFieldSet(fields))
}

// FieldSet stores the canonical names accepted in a JSON body.
type FieldSet struct{ names map[string]int }

// NewFieldSet indexes the given fields for reuse across requests.
func NewFieldSet(fields []Field) *FieldSet {
	set := &FieldSet{names: make(map[string]int, len(fields))}
	for _, f := range fields {
		if _, exists := set.names[f.Name]; f.Name != "" && !exists {
			set.names[f.Name] = len(set.names)
		}
	}
	return set
}

type objectDecoder struct {
	buf bytes.Buffer
	dec jsontext.Decoder
}

var objectDecoders = sync.Pool{New: func() any { return new(objectDecoder) }}

func noJSONField(string) (channel.Raw, bool, error) { return channel.Raw{}, false, nil }

func invalidJSONObject() error {
	return ChannelError(channel.Key{}, CategoryInvalid, "invalid_input", "the input must be a valid JSON object")
}

// ReadJSONSet reads a JSON object and checks its keys against a precompiled field set.
func ReadJSONSet(_ channel.Key, data []byte, set *FieldSet) (func(field string) (channel.Raw, bool, error), error) {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return noJSONField, nil
	}
	if data[0] != '{' {
		return nil, invalidJSONObject()
	}
	d := objectDecoders.Get().(*objectDecoder)
	// A bytes.Buffer lets jsontext read directly from data.
	d.buf = *bytes.NewBuffer(data)
	d.dec.Reset(&d.buf, channel.JSONOptions())
	defer func() {
		d.buf = bytes.Buffer{}
		d.dec.Reset(&d.buf)
		objectDecoders.Put(d)
	}()
	if _, err := d.dec.ReadToken(); err != nil {
		return nil, invalidJSONObject()
	}
	var known map[string]int
	if set != nil {
		known = set.names
	}
	var values []jsontext.Value
	var storage []byte
	var bad []FieldError
	for d.dec.PeekKind() != '}' {
		key, err := d.dec.ReadToken()
		if err != nil {
			return nil, invalidJSONObject()
		}
		name := key.String()
		index, ok := known[name]
		raw, err := d.dec.ReadValue()
		if err != nil {
			return nil, invalidJSONObject()
		}
		if !ok {
			bad = append(bad, FieldError{name, "is not a known field"})
			continue
		}
		if values == nil {
			values = make([]jsontext.Value, len(known))
			// Keep values valid after the decoder is pooled and the caller reuses data.
			storage = make([]byte, 0, len(data))
		}
		start := len(storage)
		storage = append(storage, raw...)
		values[index] = storage[start:len(storage):len(storage)]
	}
	if _, err := d.dec.ReadToken(); err != nil || d.dec.InputOffset() != int64(len(data)) {
		return nil, invalidJSONObject()
	}
	if len(bad) != 0 {
		slices.SortFunc(bad, func(a, b FieldError) int { return strings.Compare(a.Field, b.Field) })
		return nil, ValidationErrors(bad...)
	}
	if values == nil {
		return noJSONField, nil
	}
	return func(field string) (channel.Raw, bool, error) {
		if i, ok := known[field]; ok && values[i] != nil {
			return channel.Raw{JSON: values[i]}, true, nil
		}
		return channel.Raw{}, false, nil
	}, nil
}

// Normal reports whether this channel reads the field as a normal value, with its json name.
func (f Field) Normal(ch string) bool {
	kind, _, _ := channel.Tag(f.Tag, ch)
	return f.Name != "" && kind != "header" && kind != "cookie" && kind != "flag"
}

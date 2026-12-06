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
	"time"

	"github.com/origo-go/origo/internal/channel"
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
	origin  *Info
	channel string
	req     channel.Request
	own     reflect.Value
}

type inTransformer interface{ InTransform(context.Context) error }
type inValidator interface{ Validate(context.Context) error }
type cliConfirmer interface{ CLIConfirm(context.Context) string }

type inputPlan struct {
	typ            reflect.Type
	fields         []Field
	resolvers      []inputResolver
	channels       map[string]inputChannel
	hasInTransform bool
	hasValidate    bool
	isEmpty        bool
}

type inputResolver struct {
	field    Field
	resolver *resolver
}

type inputChannel struct {
	hasNormal  bool
	sources    []fieldSource
	validation []fieldValidation
	shown      map[string]string
}

type fieldSource struct {
	field           *Field
	outside, target string
	shown, want     string
	setText         textSetter
}

func (s *shared) compileInput(t reflect.Type, own bool) (*inputPlan, error) {
	info := inputInfo(t)
	p := &inputPlan{
		typ:            t,
		fields:         info.fields,
		channels:       make(map[string]inputChannel, 1+len(channel.Names)),
		hasInTransform: reflect.PointerTo(t).Implements(reflect.TypeFor[inTransformer]()),
		hasValidate:    reflect.PointerTo(t).Implements(reflect.TypeFor[inValidator]()),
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
		sources = append(sources, fieldSource{field: f, want: "must be " + describe(f.Type), setText: compileText(f.Type, nil)})
		v, err := s.compileFieldValidation(t, *f, nested)
		errs = append(errs, err)
		validation = append(validation, v)
	}
	for _, ch := range append([]string{""}, channel.Names...) {
		p.channels[ch] = compileInputChannel(ch, sources, validation)
	}
	// A typed Call can carry private or JSON-ignored state even when there are no bound fields.
	p.isEmpty = t.Kind() == reflect.Struct && t.NumField() == 0 && len(p.fields) == 0 &&
		len(p.resolvers) == 0 && !p.hasInTransform && !p.hasValidate
	return p, errors.Join(errs...)
}

func compileInputChannel(ch string, sources []fieldSource, validation []fieldValidation) inputChannel {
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
			out.validation = append(out.validation, v)
		}
		if f.Name != "" && src.shown != f.Name {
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
	v := reflect.ValueOf(in).Elem()
	ch := plan.channels[src.channel]
	for _, binding := range plan.resolvers {
		if _, err := c.resolve(ctx, binding.resolver); err != nil {
			return err
		}
	}
	if src.own.IsValid() {
		var copies []fieldCopy
		if c != nil {
			copies = c.copies[plan.typ]
		}
		src.fromCall(ctx, v, copies)
	} else if err := src.decode(v, ch.sources); err != nil {
		return err
	}
	if err := c.writeResolved(ctx, v, plan.resolvers); err != nil {
		return err
	}
	if plan.hasInTransform {
		if err := in.(inTransformer).InTransform(ctx); err != nil {
			return err
		}
		if err := c.writeResolved(ctx, v, plan.resolvers); err != nil {
			return err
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

func (c *call) writeResolved(ctx context.Context, v reflect.Value, bindings []inputResolver) error {
	for _, binding := range bindings {
		value, err := c.resolve(ctx, binding.resolver)
		if err != nil {
			return err
		}
		f := binding.field
		fieldAt(v, f.singleIdx, f.index).Set(value)
	}
	return nil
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
	if in.Type() == src.own.Type() {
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
	for _, pair := range copies {
		fieldAt(in, pair.dst.singleIdx, pair.dst.index).Set(fieldAt(src.own, pair.src.singleIdx, pair.src.index))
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
	if len(raw.Text) == 0 {
		return errors.New("no value")
	}
	if f.setText == nil {
		return errors.New("cannot be read from text")
	}
	return f.setText(v, raw.Text)
}

type textSetter func(reflect.Value, []string) error

func compileText(t reflect.Type, path []reflect.Type) textSetter {
	switch {
	case slices.Contains(path, t):
		return nil
	case reflect.PointerTo(t).Implements(textUnmarshalerT):
		return func(v reflect.Value, text []string) error {
			return v.Addr().Interface().(encoding.TextUnmarshaler).UnmarshalText([]byte(text[0]))
		}
	case t == durationT:
		return func(v reflect.Value, text []string) error {
			d, err := time.ParseDuration(text[0])
			v.SetInt(int64(d))
			return err
		}
	}
	switch k := t.Kind(); {
	case k == reflect.Pointer || k == reflect.Slice:
		elem := compileText(t.Elem(), append(path, t))
		if elem == nil {
			return nil
		}
		if k == reflect.Pointer {
			return func(v reflect.Value, text []string) error {
				v.Set(reflect.New(t.Elem()))
				return elem(v.Elem(), text)
			}
		}
		return func(v reflect.Value, text []string) error {
			v.Set(reflect.MakeSlice(t, len(text), len(text)))
			for i := range text {
				if err := elem(v.Index(i), text[i:i+1]); err != nil {
					return err
				}
			}
			return nil
		}
	case k == reflect.String:
		return func(v reflect.Value, text []string) error {
			v.SetString(text[0])
			return nil
		}
	case k == reflect.Bool:
		return func(v reflect.Value, text []string) error {
			b, err := strconv.ParseBool(text[0])
			v.SetBool(b)
			return err
		}
	case k >= reflect.Int && k <= reflect.Int64:
		bits := t.Bits()
		return func(v reflect.Value, text []string) error {
			n, err := strconv.ParseInt(text[0], 10, bits)
			v.SetInt(n)
			return err
		}
	case k >= reflect.Uint && k <= reflect.Uintptr:
		bits := t.Bits()
		return func(v reflect.Value, text []string) error {
			n, err := strconv.ParseUint(text[0], 10, bits)
			v.SetUint(n)
			return err
		}
	case k == reflect.Float32 || k == reflect.Float64:
		bits := t.Bits()
		return func(v reflect.Value, text []string) error {
			n, err := strconv.ParseFloat(text[0], bits)
			if err != nil {
				return err
			}
			if math.IsNaN(n) || math.IsInf(n, 0) {
				return errors.New("must be a finite number")
			}
			v.SetFloat(n)
			return nil
		}
	}
	return nil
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

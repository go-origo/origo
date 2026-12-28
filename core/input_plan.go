package core

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/go-origo/origo/internal/channel"
)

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
	channelArr     [8]inputChannel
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
	case "queue":
		return 7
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
	quoted          bool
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
		sources = append(sources, fieldSource{field: f, want: "must be " + describe(f.Type), setText: setText, setSingle: setSingle, quoted: f.quoted()})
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
		case "nocase", "case:ignore", "inline", "embed", "unknown", "string":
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

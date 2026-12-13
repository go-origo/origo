package grpc

import (
	"encoding"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	pb "google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

const (
	timestampName = "google.protobuf.Timestamp"
	durationName  = "google.protobuf.Duration"
)

var (
	identifier    = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]*$`)
	timeType      = reflect.TypeFor[time.Time]()
	durationType  = reflect.TypeFor[time.Duration]()
	byteType      = reflect.TypeFor[byte]()
	timestampFile = (&timestamppb.Timestamp{}).ProtoReflect().Descriptor().ParentFile().Path()
	durationFile  = (&durationpb.Duration{}).ProtoReflect().Descriptor().ParentFile().Path()
)

type fieldPlan struct {
	name   string
	number protoreflect.FieldNumber
	fd     protoreflect.FieldDescriptor
	index  []int
	value  *valuePlan
}

type valuePlan struct {
	typ            reflect.Type
	kind           protoreflect.Kind
	wellKnown      string
	seconds, nanos protoreflect.FieldDescriptor
	message        *messagePlan
	elem, key      *valuePlan
	pointer        bool
}

type messagePlan struct {
	fields []fieldPlan
	desc   *pb.DescriptorProto
	bound  bool
	name   string
}

func (m *messagePlan) bind(desc protoreflect.MessageDescriptor) {
	if m.bound {
		return
	}
	m.bound = true
	for i := range m.fields {
		f := &m.fields[i]
		f.fd = desc.Fields().ByNumber(f.number)
		v, fd := f.value, f.fd
		switch {
		case v.key != nil:
			v, fd = v.elem, fd.MapValue()
		case v.elem != nil:
			v = v.elem
		}
		if v.message != nil {
			v.message.bind(fd.Message())
		} else if v.wellKnown != "" {
			fields := fd.Message().Fields()
			v.seconds, v.nanos = fields.ByNumber(1), fields.ByNumber(2)
		}
	}
}

type schemaBuilder struct {
	root      *messagePlan
	rootNames map[string]bool
	types     map[reflect.Type]*messagePlan
	input     bool
}

type goField struct {
	name  string
	typ   reflect.Type
	tag   reflect.StructTag
	index []int
}

func requestSchema(name string, view core.View) (*messagePlan, error) {
	for _, outside := range view.Outside {
		t := outside.Field.Type
		if outside.Channel == "grpc" && channel.GRPCBinaryHeader(outside.Field.Tag) && (t.Kind() != reflect.Slice || t.Elem().Kind() != reflect.Uint8) {
			return nil, fmt.Errorf("binary gRPC metadata %q needs a byte slice", outside.Name)
		}
	}
	var fields []goField
	for _, f := range view.Fields {
		kind, _, _ := channel.Tag(f.Tag, "grpc")
		if kind != "header" {
			fields = append(fields, goField{name: f.Name, typ: f.Type, tag: f.Tag})
		}
	}
	b := newSchema(name, true)
	return b.root, b.compile(b.root, fields)
}

func responseSchema(name string, typ reflect.Type) (*messagePlan, error) {
	b := newSchema(name, false)
	if typ == nil {
		return b.root, nil
	}
	base := typ
	if base.Kind() == reflect.Pointer {
		base = base.Elem()
	}
	if base.Kind() == reflect.Struct && base != timeType {
		b.types[base] = b.root
		fields, err := structFields(base, nil, false)
		if err != nil {
			return nil, err
		}
		return b.root, b.compile(b.root, fields)
	}
	return b.root, b.compile(b.root, []goField{{name: "value", typ: typ}})
}

func newSchema(name string, input bool) *schemaBuilder {
	_, short, _ := splitName(name)
	return &schemaBuilder{
		root:  &messagePlan{name: name, desc: &pb.DescriptorProto{Name: proto.String(short)}},
		types: make(map[reflect.Type]*messagePlan),
		input: input,
	}
}

func splitName(name string) (pkg, short string, qualified bool) {
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		return name[:i], name[i+1:], true
	}
	return "", name, false
}

func structFields(typ reflect.Type, prefix []int, input bool) ([]goField, error) {
	if hasCustomEncoding(typ) {
		return nil, fmt.Errorf("protobuf cannot represent %v with custom JSON or text encoding", typ)
	}
	var fields []goField
	hasPrivate := false
	for f := range typ.Fields() {
		hasPrivate = hasPrivate || !f.IsExported()
		name, options, _ := strings.Cut(f.Tag.Get("json"), ",")
		kind, _, hasTag := channel.Tag(f.Tag, "grpc")
		use := channel.Output
		if input {
			use = channel.Input
		}
		if err := channel.Check(f.Tag, use); err != nil {
			return nil, fmt.Errorf("%s: %w", f.Name, err)
		}
		if name == "-" || !f.IsExported() && !f.Anonymous {
			if kind == "field" {
				return nil, fmt.Errorf("%s: grpc field number on an excluded field", f.Name)
			}
			continue
		}
		if input && channel.IsOutside(f.Tag) {
			return nil, fmt.Errorf("%s: metadata bindings must be at the top level", f.Name)
		}
		index := append(slices.Clone(prefix), f.Index...)
		if slices.Contains(strings.Split(options, ","), "inline") || (name == "" && f.Anonymous && !hasTag && f.Type.Kind() == reflect.Struct && f.Type != timeType) {
			if f.Type.Kind() != reflect.Struct || hasTag {
				return nil, fmt.Errorf("%s: grpc inline fields must be unnumbered structs", f.Name)
			}
			nested, err := structFields(f.Type, index, input)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", f.Name, err)
			}
			fields = append(fields, nested...)
			continue
		}
		if !f.IsExported() {
			return nil, fmt.Errorf("%s: grpc fields must be exported", f.Name)
		}
		if name == "" {
			if kind == "field" {
				return nil, fmt.Errorf("%s: grpc field number needs a json name", f.Name)
			}
			name = f.Name
		}
		fields = append(fields, goField{name, f.Type, f.Tag, index})
	}
	if hasPrivate && len(fields) == 0 {
		return nil, fmt.Errorf("protobuf cannot represent opaque struct %v", typ)
	}
	return fields, nil
}

func hasCustomEncoding(typ reflect.Type) bool {
	ptr := reflect.PointerTo(typ)
	for _, iface := range [...]reflect.Type{
		reflect.TypeFor[encoding.TextMarshaler](),
		reflect.TypeFor[encoding.TextUnmarshaler](),
		reflect.TypeFor[json.Marshaler](),
		reflect.TypeFor[json.Unmarshaler](),
		reflect.TypeFor[json.MarshalerTo](),
		reflect.TypeFor[json.UnmarshalerFrom](),
	} {
		if ptr.Implements(iface) {
			return true
		}
	}
	return false
}

func (b *schemaBuilder) compile(m *messagePlan, fields []goField) error {
	seen := map[int]bool{}
	names := make(map[string]bool, len(fields))
	jsonNames := make(map[string]string, len(fields))
	for _, f := range fields {
		if names[f.name] {
			return fmt.Errorf("%s: duplicate protobuf field name %q", m.name, f.name)
		}
		if !identifier.MatchString(f.name) {
			return fmt.Errorf("%q is not a protobuf field identifier", f.name)
		}
		names[f.name] = true
		jsonName := protobufJSONName(f.name)
		if prev, dup := jsonNames[jsonName]; dup {
			return fmt.Errorf("%s: protobuf fields %q and %q share JSON name %q", m.name, prev, f.name, jsonName)
		}
		jsonNames[jsonName] = f.name
	}
	// Protobuf derives implicit map entry names from their fields.
	for _, f := range fields {
		typ := f.typ
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		if typ.Kind() == reflect.Map {
			entry := mapEntryName(f.name)
			if names[entry] {
				return fmt.Errorf("%s: protobuf map field %q conflicts with %q", m.name, f.name, entry)
			}
			names[entry] = true
		}
	}
	if m == b.root {
		b.rootNames = names
	}
	tagged := 0
	for i, f := range fields {
		number := i + 1
		if kind, raw, _ := channel.Tag(f.tag, "grpc"); kind == "field" {
			number, _ = strconv.Atoi(raw)
			tagged++
		}
		switch {
		case number < 1 || number >= 1<<29 || number >= 19000 && number <= 19999:
			return fmt.Errorf("%s: invalid protobuf field number %d", f.name, number)
		case seen[number]:
			return fmt.Errorf("%s: duplicate protobuf field number %d", f.name, number)
		}
		seen[number] = true
		v, err := b.value(f.typ)
		if err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
		d := descriptorField(f.name, int32(number), v) //nolint:gosec // G109: number is range-checked to [1, 1<<29) above
		switch {
		case v.key != nil:
			entry := mapEntryName(f.name)
			m.desc.NestedType = append(m.desc.NestedType, &pb.DescriptorProto{
				Name:    proto.String(entry),
				Options: &pb.MessageOptions{MapEntry: proto.Bool(true)},
				Field:   []*pb.FieldDescriptorProto{descriptorField("key", 1, v.key), descriptorField("value", 2, v.elem)},
			})
			d.Type = pb.FieldDescriptorProto_TYPE_MESSAGE.Enum()
			d.TypeName = proto.String("." + m.name + "." + entry)
		case v.pointer && v.elem == nil && v.kind != protoreflect.MessageKind:
			d.Proto3Optional = proto.Bool(true)
			d.OneofIndex = proto.Int32(int32(len(m.desc.OneofDecl))) //nolint:gosec // G115: oneof count is bounded by struct field count
			oneof := "_" + f.name
			for names[oneof] {
				oneof = "X" + oneof
			}
			names[oneof] = true
			m.desc.OneofDecl = append(m.desc.OneofDecl, &pb.OneofDescriptorProto{Name: proto.String(oneof)})
		}
		m.desc.Field = append(m.desc.Field, d)
		m.fields = append(m.fields, fieldPlan{name: f.name, number: protoreflect.FieldNumber(number), index: f.index, value: v})
	}
	if tagged != 0 && tagged != len(fields) {
		return fmt.Errorf("%s mixes tagged and untagged protobuf fields", m.name)
	}
	return nil
}

func descriptorField(name string, number int32, v *valuePlan) *pb.FieldDescriptorProto {
	d := &pb.FieldDescriptorProto{
		Name:   proto.String(name),
		Number: proto.Int32(number),
		Label:  pb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
	}
	if v.elem != nil {
		d.Label = pb.FieldDescriptorProto_LABEL_REPEATED.Enum()
		v = v.elem
	}
	d.Type = pb.FieldDescriptorProto_Type(v.kind).Enum()
	if v.message != nil {
		d.TypeName = proto.String("." + v.message.name)
	} else if v.wellKnown != "" {
		d.TypeName = proto.String("." + v.wellKnown)
	}
	return d
}

func (b *schemaBuilder) value(typ reflect.Type) (*valuePlan, error) {
	v := &valuePlan{typ: typ, pointer: typ.Kind() == reflect.Pointer}
	if v.pointer {
		typ = typ.Elem()
	}
	if (typ.Kind() == reflect.Slice || typ.Kind() == reflect.Map) && hasCustomEncoding(typ) {
		return nil, fmt.Errorf("protobuf cannot preserve the custom JSON or text encoding of %v", typ)
	}
	switch {
	case typ == timeType:
		v.kind, v.wellKnown = protoreflect.MessageKind, timestampName
	case typ == durationType:
		v.kind, v.wellKnown = protoreflect.MessageKind, durationName
	case typ.Kind() == reflect.Slice && typ.Elem() == byteType:
		v.kind = protoreflect.BytesKind
	default:
		if err := b.kind(v, typ); err != nil {
			return nil, err
		}
	}
	if v.pointer && v.elem != nil {
		return nil, fmt.Errorf("protobuf cannot represent presence for %v", v.typ)
	}
	return v, nil
}

func (b *schemaBuilder) kind(v *valuePlan, typ reflect.Type) error {
	switch typ.Kind() {
	case reflect.Bool:
		v.kind = protoreflect.BoolKind
	case reflect.Int8, reflect.Int16, reflect.Int32:
		v.kind = protoreflect.Int32Kind
	case reflect.Int, reflect.Int64:
		v.kind = protoreflect.Int64Kind
	case reflect.Uint8, reflect.Uint16, reflect.Uint32:
		v.kind = protoreflect.Uint32Kind
	case reflect.Uint, reflect.Uint64:
		v.kind = protoreflect.Uint64Kind
	case reflect.Float32:
		v.kind = protoreflect.FloatKind
	case reflect.Float64:
		v.kind = protoreflect.DoubleKind
	case reflect.String:
		v.kind = protoreflect.StringKind
	case reflect.Struct:
		v.kind = protoreflect.MessageKind
		m, err := b.nested(typ)
		v.message = m
		return err
	case reflect.Slice, reflect.Map:
		elemType := typ.Elem()
		if elemType.Kind() == reflect.Pointer {
			elemType = elemType.Elem()
		}
		if elemType.Kind() == reflect.Map || elemType.Kind() == reflect.Slice && elemType.Elem() != byteType {
			return fmt.Errorf("unsupported protobuf collection element %v", typ.Elem())
		}
		if typ.Kind() == reflect.Map {
			key, err := b.value(typ.Key())
			if err != nil {
				return err
			}
			switch key.kind {
			case protoreflect.BoolKind, protoreflect.StringKind, protoreflect.Int32Kind, protoreflect.Int64Kind, protoreflect.Uint32Kind, protoreflect.Uint64Kind:
				if key.pointer {
					return fmt.Errorf("unsupported protobuf map key %v", typ.Key())
				}
			default:
				return fmt.Errorf("unsupported protobuf map key %v", typ.Key())
			}
			v.key = key
		}
		elem, err := b.value(typ.Elem())
		if err != nil {
			return err
		}
		v.elem = elem
	default:
		return fmt.Errorf("unsupported protobuf type %v", typ)
	}
	return nil
}

func (b *schemaBuilder) nested(typ reflect.Type) (*messagePlan, error) {
	if m := b.types[typ]; m != nil {
		return m, nil
	}
	suffix := ""
	if typ.Name() != "" && identifier.MatchString(typ.Name()) {
		suffix = "_" + typ.Name()
	}
	i := len(b.root.desc.NestedType) + 1
	name := fmt.Sprintf("Nested%d%s", i, suffix)
	for b.rootNames[name] {
		i++
		name = fmt.Sprintf("Nested%d%s", i, suffix)
	}
	b.rootNames[name] = true
	m := &messagePlan{
		name: b.root.name + "." + name,
		desc: &pb.DescriptorProto{Name: proto.String(name)},
	}
	b.types[typ] = m
	b.root.desc.NestedType = append(b.root.desc.NestedType, m.desc)
	fields, err := structFields(typ, nil, b.input)
	if err != nil {
		return nil, err
	}
	return m, b.compile(m, fields)
}

type descriptorResolver struct{ files *protoregistry.Files }

func (r descriptorResolver) FindFileByPath(path string) (protoreflect.FileDescriptor, error) {
	if file, err := r.files.FindFileByPath(path); err == nil {
		return file, nil
	}
	return protoregistry.GlobalFiles.FindFileByPath(path)
}

func (r descriptorResolver) FindDescriptorByName(name protoreflect.FullName) (protoreflect.Descriptor, error) {
	if d, err := r.files.FindDescriptorByName(name); err == nil {
		return d, nil
	}
	return protoregistry.GlobalFiles.FindDescriptorByName(name)
}

func buildFile(d *pb.FileDescriptorProto, resolver descriptorResolver) (protoreflect.FileDescriptor, error) {
	used := map[string]bool{}
	var scan func(*pb.DescriptorProto)
	scan = func(m *pb.DescriptorProto) {
		for _, f := range m.Field {
			used[f.GetTypeName()] = true
		}
		for _, n := range m.NestedType {
			scan(n)
		}
	}
	for _, m := range d.MessageType {
		scan(m)
	}
	if used["."+durationName] {
		d.Dependency = append(d.Dependency, durationFile)
	}
	if used["."+timestampName] {
		d.Dependency = append(d.Dependency, timestampFile)
	}
	return protodesc.NewFile(d, resolver)
}

func mapEntryName(name string) string {
	var entry strings.Builder
	for part := range strings.SplitSeq(name, "_") {
		if part != "" {
			entry.WriteString(strings.ToUpper(part[:1]))
			entry.WriteString(part[1:])
		}
	}
	entry.WriteString("Entry")
	return entry.String()
}

func protobufJSONName(name string) string {
	var camel strings.Builder
	upper := false
	for i := range len(name) {
		c := name[i]
		if c == '_' {
			upper = true
			continue
		}
		if upper && c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		camel.WriteByte(c)
		upper = false
	}
	return camel.String()
}

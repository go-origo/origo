package grpc

import (
	"fmt"
	"reflect"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const maxMessageDepth = 100

func decodeMessage(dst reflect.Value, msg protoreflect.Message, plan *messagePlan, depth int, allowUnknown bool) error {
	if depth > maxMessageDepth {
		return fmt.Errorf("protobuf message nesting exceeds %d", maxMessageDepth)
	}
	if !allowUnknown && len(msg.GetUnknown()) != 0 {
		return fmt.Errorf("unknown protobuf fields")
	}
	for _, f := range plan.fields {
		fd := f.fd
		if msg.Has(fd) {
			if err := decodeValue(dst.FieldByIndex(f.index), msg.Get(fd), f.value, depth, allowUnknown); err != nil {
				return fmt.Errorf("%s: %w", f.name, err)
			}
		}
	}
	return nil
}

func decodeValue(dst reflect.Value, src protoreflect.Value, plan *valuePlan, depth int, allowUnknown bool) error {
	if plan.pointer {
		dst.Set(reflect.New(dst.Type().Elem()))
		dst = dst.Elem()
	}
	switch {
	case plan.key != nil:
		return decodeMap(dst, src.Map(), plan, depth, allowUnknown)
	case plan.elem != nil:
		l := src.List()
		dst.Set(reflect.MakeSlice(dst.Type(), l.Len(), l.Len()))
		for i := 0; i < l.Len(); i++ {
			if err := decodeValue(dst.Index(i), l.Get(i), plan.elem, depth, allowUnknown); err != nil {
				return fmt.Errorf("item %d: %w", i, err)
			}
		}
	default:
		return decodeSingular(dst, src, plan, depth, allowUnknown)
	}
	return nil
}

// Keep the range callback and its escaping error state off the scalar path.
func decodeMap(dst reflect.Value, m protoreflect.Map, plan *valuePlan, depth int, allowUnknown bool) error {
	dst.Set(reflect.MakeMapWithSize(dst.Type(), m.Len()))
	for k, v := range m.Range {
		key := reflect.New(dst.Type().Key()).Elem()
		elem := reflect.New(dst.Type().Elem()).Elem()
		if err := decodeValue(key, k.Value(), plan.key, depth, allowUnknown); err != nil {
			return err
		}
		if err := decodeValue(elem, v, plan.elem, depth, allowUnknown); err != nil {
			return err
		}
		dst.SetMapIndex(key, elem)
	}
	return nil
}

func decodeSingular(dst reflect.Value, src protoreflect.Value, plan *valuePlan, depth int, allowUnknown bool) error {
	switch plan.kind {
	case protoreflect.MessageKind:
		msg := src.Message()
		if plan.message != nil {
			return decodeMessage(dst, msg, plan.message, depth+1, allowUnknown)
		}
		if !allowUnknown && len(msg.GetUnknown()) != 0 {
			return fmt.Errorf("unknown protobuf fields")
		}
		seconds, nanos := msg.Get(plan.seconds).Int(), int32(msg.Get(plan.nanos).Int()) //nolint:gosec // G115: protobuf nanos field is int32
		// CheckValid retains its receiver for diagnostics. Only allocate it on failure.
		if plan.wellKnown == timestampName {
			t := &timestamppb.Timestamp{Seconds: seconds, Nanos: nanos}
			if !t.IsValid() {
				return (&timestamppb.Timestamp{Seconds: seconds, Nanos: nanos}).CheckValid()
			}
			dst.Set(reflect.ValueOf(t.AsTime()))
			return nil
		}
		d := &durationpb.Duration{Seconds: seconds, Nanos: nanos}
		if !d.IsValid() {
			return (&durationpb.Duration{Seconds: seconds, Nanos: nanos}).CheckValid()
		}
		value := d.AsDuration()
		if int64(value/time.Second) != seconds || value%time.Second != time.Duration(nanos) {
			return fmt.Errorf("duration overflows time.Duration")
		}
		dst.SetInt(int64(value))
	case protoreflect.BoolKind:
		dst.SetBool(src.Bool())
	case protoreflect.StringKind:
		dst.SetString(src.String())
	case protoreflect.BytesKind:
		dst.SetBytes(append([]byte{}, src.Bytes()...))
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		dst.SetFloat(src.Float())
	case protoreflect.Int32Kind, protoreflect.Int64Kind:
		if dst.OverflowInt(src.Int()) {
			return fmt.Errorf("integer overflows %v", dst.Type())
		}
		dst.SetInt(src.Int())
	case protoreflect.Uint32Kind, protoreflect.Uint64Kind:
		if dst.OverflowUint(src.Uint()) {
			return fmt.Errorf("integer overflows %v", dst.Type())
		}
		dst.SetUint(src.Uint())
	default:
		return fmt.Errorf("unsupported protobuf kind %v", plan.kind)
	}
	return nil
}

func encodeMessage(msg protoreflect.Message, plan *messagePlan, src reflect.Value, depth int) error {
	if depth > maxMessageDepth {
		return fmt.Errorf("protobuf message nesting exceeds %d", maxMessageDepth)
	}
	for _, f := range plan.fields {
		value := src
		if len(f.index) != 0 {
			value = src.FieldByIndex(f.index)
		}
		if f.value.pointer && value.IsNil() {
			continue
		}
		fd := f.fd
		if err := encodeField(msg, fd, value, f.value, depth); err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
	}
	return nil
}

func encodeField(msg protoreflect.Message, fd protoreflect.FieldDescriptor, src reflect.Value, plan *valuePlan, depth int) error {
	switch {
	case plan.key != nil:
		m := msg.Mutable(fd).Map()
		for entries := src.MapRange(); entries.Next(); {
			key, err := encodeSingular(entries.Key(), plan.key, fd.MapKey(), depth)
			if err != nil {
				return err
			}
			elem, err := encodeSingular(entries.Value(), plan.elem, fd.MapValue(), depth)
			if err != nil {
				return err
			}
			m.Set(key.MapKey(), elem)
		}
	case plan.elem != nil:
		l := msg.Mutable(fd).List()
		for i := 0; i < src.Len(); i++ {
			elem, err := encodeSingular(src.Index(i), plan.elem, fd, depth)
			if err != nil {
				return fmt.Errorf("item %d: %w", i, err)
			}
			l.Append(elem)
		}
	default:
		v, err := encodeSingular(src, plan, fd, depth)
		if err != nil {
			return err
		}
		msg.Set(fd, v)
	}
	return nil
}

func encodeSingular(src reflect.Value, plan *valuePlan, fd protoreflect.FieldDescriptor, depth int) (protoreflect.Value, error) {
	if plan.pointer {
		if src.IsNil() {
			return protoreflect.Value{}, fmt.Errorf("nil collection element")
		}
		src = src.Elem()
	}
	switch plan.kind {
	case protoreflect.MessageKind:
		switch plan.wellKnown {
		case timestampName:
			t := timestamppb.New(src.Interface().(time.Time))
			if err := t.CheckValid(); err != nil {
				return protoreflect.Value{}, err
			}
			return protoreflect.ValueOfMessage(t.ProtoReflect()), nil
		case durationName:
			d := durationpb.New(time.Duration(src.Int()))
			return protoreflect.ValueOfMessage(d.ProtoReflect()), nil
		default:
			msg := dynamicpb.NewMessage(fd.Message())
			err := encodeMessage(msg, plan.message, src, depth+1)
			return protoreflect.ValueOfMessage(msg), err
		}
	case protoreflect.BoolKind:
		return protoreflect.ValueOfBool(src.Bool()), nil
	case protoreflect.StringKind:
		if !utf8.ValidString(src.String()) {
			return protoreflect.Value{}, fmt.Errorf("invalid UTF-8")
		}
		return protoreflect.ValueOfString(src.String()), nil
	case protoreflect.BytesKind:
		return protoreflect.ValueOfBytes(append([]byte{}, src.Bytes()...)), nil
	case protoreflect.FloatKind:
		return protoreflect.ValueOfFloat32(float32(src.Float())), nil
	case protoreflect.DoubleKind:
		return protoreflect.ValueOfFloat64(src.Float()), nil
	case protoreflect.Int32Kind:
		return protoreflect.ValueOfInt32(int32(src.Int())), nil //nolint:gosec // G115: schema maps only int8/int16/int32 to Int32Kind
	case protoreflect.Int64Kind:
		return protoreflect.ValueOfInt64(src.Int()), nil
	case protoreflect.Uint32Kind:
		return protoreflect.ValueOfUint32(uint32(src.Uint())), nil //nolint:gosec // G115: schema maps only uint8/uint16/uint32 to Uint32Kind
	case protoreflect.Uint64Kind:
		return protoreflect.ValueOfUint64(src.Uint()), nil
	default:
		return protoreflect.Value{}, fmt.Errorf("unsupported protobuf kind %v", plan.kind)
	}
}

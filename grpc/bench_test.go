package grpc

import (
	"reflect"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/dynamicpb"
)

func BenchmarkDecodeProtobuf(b *testing.B) {
	m := conversionMethod(b, false)
	wire := conversionWire(b, m)
	b.ReportAllocs()
	for b.Loop() {
		msg := dynamicpb.NewMessage(m.request)
		if err := proto.Unmarshal(wire, msg); err != nil {
			b.Fatal(err)
		}
		if _, err := m.run(b.Context(), msg); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkConvertDuration(b *testing.B) {
	m := conversionMethod(b, false)
	msg := dynamicpb.NewMessage(m.request)
	if err := proto.Unmarshal(conversionWire(b, m), msg); err != nil {
		b.Fatal(err)
	}
	f := m.fields["delay"]
	dst := reflect.New(f.value.typ).Elem()
	src := msg.Get(f.fd)
	b.ReportAllocs()
	for b.Loop() {
		if err := decodeValue(dst, src, f.value, 0, false); err != nil {
			b.Fatal(err)
		}
	}
}

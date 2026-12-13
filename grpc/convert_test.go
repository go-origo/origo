package grpc

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
)

func conversionMethod(t testing.TB, allowUnknown bool) *method {
	t.Helper()
	app := boot.New(testApp{}, New(Config{AllowUnknownFields: allowUnknown}))
	cmd := app.GRPC("Service/Convert").Command(func(_ context.Context, in payload) (payload, core.NoErrors) {
		return in, nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	m, _, err := compileMethod(cmd.Info())
	if err != nil {
		t.Fatal(err)
	}
	m.allowUnknown = allowUnknown
	bindTestMethod(t, m)
	return m
}

func bindTestMethod(t testing.TB, m *method) {
	t.Helper()
	file := newFile("")
	file.services[m.service] = []*method{m}
	if _, err := file.build(descriptorResolver{files: new(protoregistry.Files)}); err != nil {
		t.Fatal(err)
	}
}

func TestUnknownFieldsPolicy(t *testing.T) {
	unknown := protowire.AppendVarint(protowire.AppendTag(nil, 111, protowire.VarintType), 1)
	name := protowire.AppendString(protowire.AppendTag(nil, 5, protowire.BytesType), "demo")
	nested := protowire.AppendBytes(protowire.AppendTag(nil, 7, protowire.BytesType), unknown)
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprint(allow), func(t *testing.T) {
			app, srv := echoApp(Config{AllowUnknownFields: allow})
			cc := connect(t, app, srv)
			for _, fields := range [][]byte{unknown, nested, append(append([]byte{}, unknown...), nested...)} {
				// Empty's codec preserves unknown bytes, so Invoke sends the new fields on the wire.
				in := &emptypb.Empty{}
				in.ProtoReflect().SetUnknown(append(append([]byte{}, name...), fields...))
				var out emptypb.Empty
				err := cc.Invoke(metadata.NewOutgoingContext(t.Context(), metadata.Pairs("x-token", "demo")), "/demo.v1.Echo/RoundTrip", in, &out)
				if allow && (err != nil || len(out.ProtoReflect().GetUnknown()) == 0) || !allow && status.Code(err) != codes.InvalidArgument {
					t.Fatalf("allow unknown %t, bytes %x: %v", allow, fields, err)
				}
			}
		})
	}
}

func TestInvalidSchemaTags(t *testing.T) {
	type unnamed struct {
		Value string `grpc:"field=1"`
	}
	t.Run("output", func(t *testing.T) {
		app := boot.New(testApp{}, New(Config{}))
		app.GRPC("Service/Check").Command(func(context.Context, core.NoInput) (unnamed, core.NoErrors) {
			return unnamed{}, nil
		})
		if err := app.Build(); err == nil || !strings.Contains(err.Error(), "needs a json name") {
			t.Fatalf("Build = %v", err)
		}
	})
	t.Run("input", func(t *testing.T) {
		app := boot.New(testApp{}, New(Config{}))
		app.GRPC("Service/Check").Command(func(context.Context, unnamed) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
		if err := app.Build(); err == nil || !strings.Contains(err.Error(), "needs json") {
			t.Fatalf("Build = %v", err)
		}
	})
	t.Run("binary metadata", func(t *testing.T) {
		type input struct {
			Value string `grpc:"header=X-Data-Bin"`
		}
		app := boot.New(testApp{}, New(Config{}))
		app.GRPC("Service/Check").Command(func(context.Context, input) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
		if err := app.Build(); err == nil || !strings.Contains(err.Error(), "needs a byte slice") {
			t.Fatalf("Build = %v", err)
		}
	})
	t.Run("raw bytes", func(t *testing.T) {
		type input struct {
			Value []byte `grpc:"header=X-Data-Bin"`
		}
		srv := New(Config{})
		app := boot.New(testApp{}, srv)
		raw := []byte{0, 0xff, 'a'}
		cmd := app.GRPC("Service/Check").Command(func(_ context.Context, in input) (core.NoOutput, core.NoErrors) {
			if string(in.Value) != string(raw) {
				return core.NoOutput{}, fmt.Errorf("binary header = %x", in.Value)
			}
			return core.NoOutput{}, nil
		})
		cc := connect(t, app, srv)
		ctx := metadata.NewOutgoingContext(t.Context(), metadata.Pairs("x-data-bin", string(raw)))
		if err := cc.Invoke(ctx, "/Service/Check", &emptypb.Empty{}, &emptypb.Empty{}); err != nil {
			t.Fatalf("%s: %v", cmd.Info(), err)
		}
	})
}

type identityFailure struct {
	core.NotFound[identityFailure]
}

func TestErrorIdentity(t *testing.T) {
	want := &identityFailure{}
	var raw error = want
	wrapped := fmt.Errorf("handler: %w", raw)
	srv := New(Config{})
	app := boot.New(testApp{}, srv)
	app.WithGRPC(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		got := next(ctx)
		if ptr, ok := errors.AsType[*identityFailure](got); got != wrapped || !ok || ptr != want {
			t.Errorf("middleware error = %#v, want the original wrapped failure", got)
		}
		return got
	}).GRPC("Service/Check").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[identityFailure]) {
		return core.NoOutput{}, wrapped
	})
	cc := connect(t, app, srv)
	if err := cc.Invoke(t.Context(), "/Service/Check", &emptypb.Empty{}, &emptypb.Empty{}); status.Code(err) != codes.NotFound {
		t.Fatalf("Invoke = %v, want NotFound", err)
	}
}

func conversionWire(t testing.TB, m *method) []byte {
	t.Helper()
	msg := dynamicpb.NewMessage(m.request)
	name := m.request.Fields().ByName("name")
	msg.Set(name, protoreflect.ValueOfString("sample"))
	delay := m.request.Fields().ByName("delay")
	msg.Mutable(delay).Message().Set(delay.Message().Fields().ByNumber(1), protoreflect.ValueOfInt64(int64(time.Minute/time.Second)))
	out, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func FuzzWireDecode(f *testing.F) {
	strict, permissive := conversionMethod(f, false), conversionMethod(f, true)
	f.Add(conversionWire(f, strict))
	f.Add([]byte{0xff})
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, wire []byte) {
		if len(wire) > 65536 {
			t.Skip()
		}
		in := dynamicpb.NewMessage(strict.request)
		if err := (proto.UnmarshalOptions{RecursionLimit: 110}).Unmarshal(wire, in); err != nil {
			return
		}
		_, strictErr := strict.run(t.Context(), in)
		in = dynamicpb.NewMessage(permissive.request)
		if err := (proto.UnmarshalOptions{RecursionLimit: 110}).Unmarshal(wire, in); err != nil {
			t.Fatal(err)
		}
		_, permissiveErr := permissive.run(t.Context(), in)
		if strictErr == nil && permissiveErr != nil {
			t.Fatalf("strict accepted bytes that permissive rejected: %v", permissiveErr)
		}
	})
}

func TestWellKnownFieldValidation(t *testing.T) {
	m := conversionMethod(t, false)
	for _, tc := range []struct {
		field   string
		seconds int64
		nanos   int32
		want    string
	}{
		{"delay", 1, -1, "different signs"},
		{"delay", 10_000_000_000, 0, "overflows time.Duration"},
		{"when", 0, -1, "out-of-range nanos"},
		{"when", 253402300800, 0, "after 9999"},
	} {
		f := m.fields[tc.field]
		msg := dynamicpb.NewMessage(f.fd.Message())
		fields := msg.Descriptor().Fields()
		msg.Set(fields.ByNumber(1), protoreflect.ValueOfInt64(tc.seconds))
		msg.Set(fields.ByNumber(2), protoreflect.ValueOfInt32(tc.nanos))
		dst := reflect.New(f.value.typ).Elem()
		err := decodeValue(dst, protoreflect.ValueOfMessage(msg), f.value, 0, false)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s (%d, %d): got %v, want %q", tc.field, tc.seconds, tc.nanos, err, tc.want)
		}
	}
}

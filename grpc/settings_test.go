package grpc

import (
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/go-origo/origo/internal/boot"
)

func TestAllowUnknownFieldsPerMethod(t *testing.T) {
	unknown := protowire.AppendVarint(protowire.AppendTag(nil, 111, protowire.VarintType), 1)
	name := protowire.AppendString(protowire.AppendTag(nil, 5, protowire.BytesType), "demo")
	for _, global := range []bool{false, true} {
		s := New(Config{AllowUnknownFields: global})
		app := boot.New(testApp{}, s)
		svc := app.GRPC("demo.v1.Echo").Branch()
		svc.GRPC("Default").Command(echo)
		svc.GRPC("Flipped").Set(AllowUnknownFields, !global).Command(echo)
		cc := connect(t, app, s)
		for method, allowed := range map[string]bool{"Default": global, "Flipped": !global} {
			in := &emptypb.Empty{}
			in.ProtoReflect().SetUnknown(append(append([]byte{}, name...), unknown...))
			var out emptypb.Empty
			err := cc.Invoke(metadata.NewOutgoingContext(t.Context(), metadata.Pairs("x-token", "demo")), "/demo.v1.Echo/"+method, in, &out)
			if allowed && err != nil || !allowed && status.Code(err) != codes.InvalidArgument {
				t.Errorf("global %t, %s: err = %v, want allowed %t", global, method, err, allowed)
			}
		}
	}
}

func TestAllowUnknownFieldsRejectsNonBool(t *testing.T) {
	app := boot.New(testApp{}, New(Config{}))
	app.GRPC("demo.v1.Echo/RoundTrip").Set(AllowUnknownFields, "yes").Command(echo)
	if err := app.Build(); err == nil || !strings.Contains(err.Error(), "grpc.AllowUnknownFields requires a bool value, got string") {
		t.Fatalf("Build = %v", err)
	}
}

package grpc

import (
	"testing"

	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
)

type optionsApp struct {
	core.Core[optionsApp]
	GRPCOptions[optionsApp]
}

func TestGRPCOptionsMethod(t *testing.T) {
	s := New(Config{})
	app := boot.New(optionsApp{}, s)
	app.GRPC("demo.v1.Echo/Lenient").AllowUnknownFields(true).Command(echo)
	cc := connect(t, app, s)
	in := &emptypb.Empty{}
	name := protowire.AppendString(protowire.AppendTag(nil, 5, protowire.BytesType), "demo")
	in.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(name, 111, protowire.VarintType), 1))
	var out emptypb.Empty
	if err := cc.Invoke(metadata.NewOutgoingContext(t.Context(), metadata.Pairs("x-token", "demo")), "/demo.v1.Echo/Lenient", in, &out); err != nil {
		t.Fatal(err)
	}
}

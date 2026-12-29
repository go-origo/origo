package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	channelgrpc "github.com/go-origo/origo/grpc"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestScheduleWindow(t *testing.T) {
	rpc := channelgrpc.New(channelgrpc.Config{Reflection: true})
	if _, err := origo.New(options(rpc)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	listener := bufconn.Listen(1 << 20)
	done := make(chan error, 1)
	go func() { done <- rpc.ServeListener(ctx, listener) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	client, err := grpc.NewClient("passthrough:///todo",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	stream, err := reflectionv1.NewServerReflectionClient(client).ServerReflectionInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.CloseSend()
	const service, method = "todo.v1.Todos", "ScheduleWindow"
	if err := stream.Send(&reflectionv1.ServerReflectionRequest{
		MessageRequest: &reflectionv1.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: service + "." + method},
	}); err != nil {
		t.Fatal(err)
	}
	reply, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	raw := reply.GetFileDescriptorResponse().GetFileDescriptorProto()
	if len(raw) != 2 {
		t.Fatalf("want service and duration descriptors, got %v", reply.GetErrorResponse())
	}
	var fd descriptorpb.FileDescriptorProto
	if err := proto.Unmarshal(raw[0], &fd); err != nil {
		t.Fatal(err)
	}
	file, err := protodesc.NewFile(&fd, protoregistry.GlobalFiles)
	if err != nil {
		t.Fatal(err)
	}
	desc := file.Services().ByName("Todos").Methods().ByName(method)
	in, out := dynamicpb.NewMessage(desc.Input()), dynamicpb.NewMessage(desc.Output())
	if err := protojson.Unmarshal([]byte(`{"start":"2s","end":"5s"}`), in); err != nil {
		t.Fatal(err)
	}
	if err := client.Invoke(ctx, "/"+service+"/"+method, in, out); err != nil {
		t.Fatal(err)
	}
	want := dynamicpb.NewMessage(desc.Output())
	if err := protojson.Unmarshal([]byte(`{"span":"3s","by":"demo"}`), want); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(out, want) {
		t.Fatalf("response = %v, want %v", out, want)
	}
	if span := desc.Output().Fields().ByNumber(1); span.Message().FullName() != durationpb.File_google_protobuf_duration_proto.Messages().Get(0).FullName() {
		t.Errorf("field 1 = %v, want protobuf Duration", span)
	}
}

func TestErrorIdentity(t *testing.T) {
	want := errors.New("schedule backend unavailable")
	wrapped := fmt.Errorf("schedule window: %w", want)
	var cmd *core.Command[core.NoInput, core.NoOutput]
	o := options(channelgrpc.New(channelgrpc.Config{}))
	baseRegister := o.Register
	o.Register = func(app *App) {
		baseRegister(app)
		cmd = app.GRPC("todo.v1.Todos/Fail").With(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
			got := next(ctx)
			if got != wrapped {
				t.Errorf("middleware received %v, want original error %v", got, wrapped)
			}
			return got
		}).Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, wrapped
		})
	}
	if _, err := origo.New(o); err != nil {
		t.Fatal(err)
	}
	if _, got := cmd.Call(t.Context(), core.NoInput{}); got != wrapped || !errors.Is(got, want) {
		t.Fatalf("Call = %v, want original wrapped error %v", got, wrapped)
	}
}

func TestProtoCommand(t *testing.T) {
	var out bytes.Buffer
	o := options(channelgrpc.New(channelgrpc.Config{}))
	o.Channels[1] = cli.New(cli.Config{Out: &out})
	app, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Exec(t.Context(), "proto"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "service Todos") || !strings.Contains(out.String(), "rpc ScheduleWindow") {
		t.Fatalf("proto output:\n%s", out.String())
	}
}

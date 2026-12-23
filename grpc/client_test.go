package grpc

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
)

func TestClientAddr(t *testing.T) {
	s := New(Config{})
	app := boot.New(testApp{}, s)
	var got string
	app.GRPC("demo.v1.Client/Who").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
		got = core.ClientNetwork(ctx).String()
		return core.NoOutput{}, nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.ServeListener(ctx, listener) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	cc, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	reply := dynamicpb.NewMessage((&emptypb.Empty{}).ProtoReflect().Descriptor())
	if err := cc.Invoke(t.Context(), "/demo.v1.Client/Who", &emptypb.Empty{}, reply); err != nil {
		t.Fatal(err)
	}
	if got != "127.0.0.1/32" {
		t.Errorf("client network = %q, want 127.0.0.1/32", got)
	}
}

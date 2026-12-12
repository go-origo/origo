package grpc

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
)

func TestShutdown(t *testing.T) {
	for _, force := range []bool{false, true} {
		name, timeout := "graceful", time.Second
		if force {
			name, timeout = "forced", 20*time.Millisecond
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			serverCtx, shutdown := context.WithCancel(ctx)
			defer shutdown()
			entered := make(chan context.Context, 1)
			release := make(chan struct{})
			s := New(Config{ShutdownTimeout: timeout})
			app := boot.New(testApp{}, s)
			app.GRPC("test.Service/Work").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				entered <- ctx
				select {
				case <-release:
				case <-ctx.Done():
				}
				return core.NoOutput{}, nil
			})
			if err := app.Build(); err != nil {
				t.Fatal(err)
			}
			listener := bufconn.Listen(1 << 20)
			served := make(chan error, 1)
			go func() { served <- s.ServeListener(serverCtx, listener) }()
			cc, err := grpc.NewClient("passthrough:///test",
				grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
					return listener.DialContext(ctx)
				}),
				grpc.WithTransportCredentials(insecure.NewCredentials()),
			)
			if err != nil {
				t.Fatal(err)
			}
			defer cc.Close()

			called := make(chan error, 1)
			go func() {
				called <- cc.Invoke(ctx, "/test.Service/Work", &emptypb.Empty{}, &emptypb.Empty{})
			}()
			var rpcCtx context.Context
			select {
			case rpcCtx = <-entered:
			case err := <-called:
				t.Fatalf("call ended before handler started: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if _, ok := rpcCtx.Deadline(); !ok {
				t.Error("client deadline was missing from command context")
			}
			shutdown()
			if !force {
				close(release)
			}
			select {
			case err := <-called:
				want := codes.OK
				if force {
					want = codes.Unavailable
				}
				if got := status.Code(err); got != want {
					t.Errorf("call status = %s, want %s: %v", got, want, err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			select {
			case err := <-served:
				var want error
				if force {
					want = ErrShutdownTimeout
				}
				if !errors.Is(err, want) {
					t.Errorf("ServeListener = %v, want %v", err, want)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

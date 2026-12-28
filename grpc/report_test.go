package grpc

import (
	"context"
	"errors"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
)

func TestErrorsAreReportedOnce(t *testing.T) {
	broken, refused := errors.New("disk is full"), errors.New("the interceptor broke")
	var mu sync.Mutex
	var got []error
	var channels []string
	s := New(Config{ServerOptions: []grpc.ServerOption{grpc.UnaryInterceptor(
		func(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
			out, err := next(ctx, req)
			if info.FullMethod == "/demo.Reports/Intercepted" {
				return nil, refused
			}
			return out, err
		},
	)}})
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(nil),
		Config: origo.Config{Channels: []core.Channel{s}, Errors: origo.Errors{Report: func(ctx context.Context, err error) {
			mu.Lock()
			defer mu.Unlock()
			got, channels = append(got, err), append(channels, core.Current(ctx).Channel)
		}}},
		Routes: func(a *core.App) {
			ok := func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil }
			a.GRPC("demo.Reports/Fails").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, broken })
			a.GRPC("demo.Reports/Declares").Command(failWith(notFound{}))
			a.GRPC("demo.Reports/Intercepted").Command(ok)
			a.GRPC("demo.Reports/Streams").Stream(func(context.Context, core.NoInput, *core.Stream[string]) core.NoErrors { return broken })
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cc := connectWithCredentials(t, app, s, insecure.NewCredentials())
	take := func() ([]error, []string) {
		mu.Lock()
		defer mu.Unlock()
		errs, chs := got, channels
		got, channels = nil, nil
		return errs, chs
	}
	for method, want := range map[string]error{"Fails": broken, "Declares": nil, "Intercepted": refused} {
		if err := cc.Invoke(t.Context(), "/demo.Reports/"+method, new(emptypb.Empty), new(emptypb.Empty)); err == nil {
			t.Errorf("%s did not fail", method)
		}
		errs, chs := take()
		if want == nil {
			if len(errs) != 0 {
				t.Errorf("%s reported %v, want nothing", method, errs)
			}
			continue
		}
		if len(errs) != 1 || !errors.Is(errs[0], want) || chs[0] != "grpc" {
			t.Errorf("%s reported %v on %q, want %v once", method, errs, chs, want)
		}
	}

	stream, err := cc.NewStream(t.Context(), &grpc.StreamDesc{ServerStreams: true}, "/demo.Reports/Streams")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(stream.SendMsg(new(emptypb.Empty)), stream.CloseSend()); err != nil {
		t.Fatal(err)
	}
	if err := stream.RecvMsg(new(emptypb.Empty)); status.Code(err) != codes.Internal {
		t.Errorf("stream = %v, want an internal error", err)
	}
	if errs, _ := take(); len(errs) != 1 || !errors.Is(errs[0], broken) {
		t.Errorf("the stream reported %v, want %v once", errs, broken)
	}
}

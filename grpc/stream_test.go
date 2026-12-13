package grpc

import (
	"context"
	"errors"
	"io"
	"net"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
)

type streamMissing struct{ core.NotFound[streamMissing] }

type countIn struct {
	Value int32 `json:"value"`
}

var serverStream = &grpc.StreamDesc{ServerStreams: true}

func openStream(t *testing.T, ctx context.Context, cc *grpc.ClientConn, method string, n int32) grpc.ClientStream {
	t.Helper()
	stream, err := cc.NewStream(ctx, serverStream, method)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.SendMsg(wrapperspb.Int32(n)); err != nil {
		t.Fatal(err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	return stream
}

func recvAll(stream grpc.ClientStream) ([]string, error) {
	var got []string
	for {
		var out wrapperspb.StringValue
		if err := stream.RecvMsg(&out); err != nil {
			if errors.Is(err, io.EOF) {
				return got, nil
			}
			return got, err
		}
		got = append(got, out.Value)
	}
}

func TestServerStream(t *testing.T) {
	s := New(Config{Reflection: true})
	app := boot.New(testApp{}, s)
	app.GRPC("demo.v1.Counter/Count").Stream(func(ctx context.Context, in countIn, st *core.Stream[string]) core.Err[streamMissing] {
		core.SetResponseHeader(ctx, "X-Total", strconv.Itoa(int(in.Value)))
		for i := range in.Value {
			if err := st.Send("item" + strconv.Itoa(int(i))); err != nil {
				return err
			}
		}
		if in.Value == 3 {
			return streamMissing{}
		}
		return nil
	})
	cc := connect(t, app, s)

	stream := openStream(t, t.Context(), cc, "/demo.v1.Counter/Count", 2)
	got, err := recvAll(stream)
	if err != nil || !reflect.DeepEqual(got, []string{"item0", "item1"}) {
		t.Fatalf("got %v, %v", got, err)
	}
	if h, _ := stream.Header(); !reflect.DeepEqual(h.Get("x-total"), []string{"2"}) {
		t.Errorf("header = %v", h)
	}

	stream = openStream(t, t.Context(), cc, "/demo.v1.Counter/Count", 3)
	got, err = recvAll(stream)
	if len(got) != 3 || status.Code(err) != codes.NotFound {
		t.Fatalf("got %v, %v; want 3 items then NotFound", got, err)
	}

	stream = openStream(t, t.Context(), cc, "/demo.v1.Counter/Count", 0)
	if got, err = recvAll(stream); err != nil || len(got) != 0 {
		t.Fatalf("empty stream: %v, %v", got, err)
	}
	if h, _ := stream.Header(); !reflect.DeepEqual(h.Get("x-total"), []string{"0"}) {
		t.Errorf("header without items = %v", h)
	}

	files, err := ProtoFiles(app)
	if err != nil {
		t.Fatal(err)
	}
	proto := string(files["demo/v1/api.proto"])
	if !strings.Contains(proto, "rpc Count (.demo.v1.Counter_CountRequest) returns (stream .demo.v1.Counter_CountResponse);") {
		t.Errorf("proto:\n%s", proto)
	}
}

func TestServerStreamReflection(t *testing.T) {
	s := New(Config{Reflection: true})
	app := boot.New(testApp{}, s)
	app.GRPC("demo.v1.Echo/RoundTrip").Stream(func(context.Context, payload, *core.Stream[payload]) core.NoErrors { return nil })
	cc := connect(t, app, s)
	if m := reflectedMethod(t, cc); !m.IsStreamingServer() || m.IsStreamingClient() {
		t.Fatalf("reflected method streams: server=%v client=%v", m.IsStreamingServer(), m.IsStreamingClient())
	}
}

func TestServerStreamClientCancel(t *testing.T) {
	s := New(Config{})
	app := boot.New(testApp{}, s)
	stopped := make(chan error, 1)
	app.GRPC("Service/Forever").Stream(func(_ context.Context, _ countIn, st *core.Stream[string]) core.NoErrors {
		for {
			if err := st.Send("tick"); err != nil {
				stopped <- err
				return err
			}
		}
	})
	cc := connect(t, app, s)
	ctx, cancel := context.WithCancel(t.Context())
	stream := openStream(t, ctx, cc, "/Service/Forever", 0)
	var out wrapperspb.StringValue
	if err := stream.RecvMsg(&out); err != nil || out.Value != "tick" {
		t.Fatalf("first item: %q, %v", out.Value, err)
	}
	cancel()
	select {
	case err := <-stopped:
		if err == nil {
			t.Fatal("Send succeeded after cancel")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the command kept running after the client canceled")
	}
}

func TestServerStreamShutdown(t *testing.T) {
	s := New(Config{ShutdownTimeout: 10 * time.Second})
	app := boot.New(testApp{}, s)
	app.GRPC("Service/Wait").Stream(func(ctx context.Context, _ countIn, st *core.Stream[string]) core.NoErrors {
		if err := st.Send("open"); err != nil {
			return err
		}
		<-ctx.Done()
		return nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	listener := bufconn.Listen(1 << 20)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.ServeListener(ctx, listener) }()
	cc, err := grpc.NewClient("passthrough:///test",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	stream := openStream(t, t.Context(), cc, "/Service/Wait", 0)
	var out wrapperspb.StringValue
	if err := stream.RecvMsg(&out); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an open stream held graceful shutdown")
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("shutdown took %v", time.Since(start))
	}
	if _, err := recvAll(stream); err != nil && status.Code(err) != codes.Unavailable {
		t.Errorf("stream end: %v", err)
	}
}

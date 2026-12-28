package billinge2e_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	grpcgo "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/billing"
	"github.com/go-origo/origo/billing/billingtest"
	"github.com/go-origo/origo/grpc"

	"github.com/go-origo/origo/billing/internal/billinge2e"
)

// A subscription is required on every channel.
func TestChannels(t *testing.T) {
	o, pay := billingtest.Isolate(billinge2e.Options())
	user := func(ctx context.Context) context.Context { return auth.WithUser(ctx, &ana) }
	rpc := grpc.New(grpc.Config{ServerOptions: []grpcgo.ServerOption{grpcgo.UnaryInterceptor(
		func(ctx context.Context, req any, _ *grpcgo.UnaryServerInfo, next grpcgo.UnaryHandler) (any, error) {
			return next(user(ctx), req)
		},
	)}})
	o.Config.Channels = append(o.Config.Channels, rpc)
	var app *billinge2e.App
	routes := o.Routes
	o.Routes = func(a *billinge2e.App) {
		app = a
		routes(a)
		a.WithSubscription("pro").GRPC("reports.v1.Reports/List").Command(billinge2e.Reports)
	}
	c := start(t, o, nil)
	ws, cc := dialWS(t, app), dialGRPC(t, rpc)
	invoke := func() error {
		return cc.Invoke(t.Context(), "/reports.v1.Reports/List", &emptypb.Empty{}, &emptypb.Empty{})
	}

	const code, category = "subscription_required", "payment_required"
	c.HTTP("GET /reports", as(ana)).Status(402).Code(code).Category(category)
	c.CLIContext(user(t.Context()), "reports").Status(4).Code(code).Category(category)
	c.MCP("reports", nil, as(ana)).Code(code)
	if got := ws("reports"); !strings.Contains(got, code) {
		t.Errorf("WebSocket answered %s", got)
	}
	if err := invoke(); status.Code(err) != codes.PermissionDenied || !strings.Contains(status.Convert(err).Message(), "A subscription is required.") {
		t.Errorf("gRPC answered %v", err)
	}

	c.run(func(ctx context.Context) error {
		_, err := billing.For(ana).NewSubscription("pro").Checkout(ctx)
		return err
	})
	pay.Pay(t, ana)
	c.HTTP("GET /reports", as(ana)).OK()
	c.CLIContext(user(t.Context()), "reports").OK()
	c.MCP("reports", nil, as(ana)).OK()
	if got := ws("reports"); strings.Contains(got, "error") {
		t.Errorf("WebSocket answered %s", got)
	}
	if err := invoke(); err != nil {
		t.Errorf("gRPC answered %v", err)
	}
}

func dialGRPC(t *testing.T, s *grpc.Server) *grpcgo.ClientConn {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.ServeListener(ctx, l) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	cc, err := grpcgo.NewClient(l.Addr().String(), grpcgo.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

// dialWS connects as Ana and returns a function that calls a method without input.
func dialWS(t *testing.T, app *billinge2e.App) func(method string) string {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", server(t, app).Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	_, _ = fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n\r\n", key)
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, nil)
	if err != nil || res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake: %v, %v", res, err)
	}
	return func(method string) string {
		t.Helper()
		msg := fmt.Sprintf(`{"id":1,"method":%q,"input":{}}`, method)
		if _, err := conn.Write(append([]byte{0x81, 0x80 | byte(len(msg)), 0, 0, 0, 0}, msg...)); err != nil {
			t.Fatal(err)
		}
		var head [2]byte
		if _, err := io.ReadFull(br, head[:]); err != nil {
			t.Fatal(err)
		}
		n := int(head[1] & 0x7f)
		if n == 126 {
			if _, err := io.ReadFull(br, head[:]); err != nil {
				t.Fatal(err)
			}
			n = int(head[0])<<8 | int(head[1])
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(br, body); err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
}

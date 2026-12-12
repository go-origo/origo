package grpc

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding/gzip"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
)

func TestTLSAndGzip(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		DNSNames:     []string{"test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	s := New(Config{
		TLS:           &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}},
		ServerOptions: []grpc.ServerOption{grpc.Creds(insecure.NewCredentials())},
	})
	app := boot.New(testApp{}, s)
	app.GRPC("test.Service/Echo").Command(func(_ context.Context, in struct {
		Value string `json:"value"`
	}) (string, core.NoErrors) {
		return in.Value, nil
	})
	compression := make(responseCompression, 1)
	cc := connectWithCredentials(t, app, s, credentials.NewTLS(&tls.Config{RootCAs: roots, ServerName: "test"}), grpc.WithStatsHandler(compression))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out := new(wrapperspb.StringValue)
	if err := cc.Invoke(ctx, "/test.Service/Echo", wrapperspb.String("compressed"), out, grpc.UseCompressor(gzip.Name)); err != nil {
		t.Fatal(err)
	}
	select {
	case encoding := <-compression:
		if encoding != gzip.Name {
			t.Errorf("response compression = %q, want gzip", encoding)
		}
	default:
		t.Error("missing response headers")
	}
	if out.Value != "compressed" {
		t.Fatalf("echo = %q", out.Value)
	}
}

// responseCompression records the negotiated encoding from response headers.
type responseCompression chan string

func (responseCompression) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}
func (responseCompression) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}
func (responseCompression) HandleConn(context.Context, stats.ConnStats) {}
func (c responseCompression) HandleRPC(_ context.Context, event stats.RPCStats) {
	if header, ok := event.(*stats.InHeader); ok {
		c <- header.Compression
	}
}

func TestHealthRejectsConflictingService(t *testing.T) {
	app := boot.New(testApp{}, New(Config{Health: true}))
	cmd := app.GRPC("grpc.health.v1.Health/Custom").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	})
	err := app.Build()
	if err == nil || !strings.Contains(err.Error(), cmd.Info().At) || !strings.Contains(err.Error(), "reserved for health") {
		t.Fatalf("Build error = %v", err)
	}
}

func TestHealth(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	serverCtx, shutdown := context.WithCancel(ctx)
	defer shutdown()
	s := New(Config{Health: true})
	app := boot.New(testApp{}, s)
	registerResponse[core.NoOutput](app, "test.Status/Ping")
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	listener := bufconn.Listen(1 << 20)
	done := make(chan error, 1)
	go func() { done <- s.ServeListener(serverCtx, listener) }()
	t.Cleanup(func() {
		shutdown()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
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
	client := healthpb.NewHealthClient(cc)
	check, err := client.Check(ctx, &healthpb.HealthCheckRequest{Service: "test.Status"})
	if err != nil || check.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("check = %v, %v", check, err)
	}
	watch, err := client.Watch(ctx, &healthpb.HealthCheckRequest{Service: "test.Status"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []healthpb.HealthCheckResponse_ServingStatus{
		healthpb.HealthCheckResponse_SERVING,
		healthpb.HealthCheckResponse_NOT_SERVING,
	} {
		got, err := watch.Recv()
		if err != nil || got.GetStatus() != want {
			t.Fatalf("watch = %v, %v, want %s", got, err, want)
		}
		shutdown()
	}
}

func TestServerConfigValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg      Config
		shutdown time.Duration
		err      string
	}{
		"zero":     {shutdown: 10 * time.Second},
		"positive": {cfg: Config{MaxRecvMsgSize: 1, MaxSendMsgSize: 2, ShutdownTimeout: time.Second}, shutdown: time.Second},
		"receive":  {cfg: Config{MaxRecvMsgSize: -1}, err: "grpc: MaxRecvMsgSize must be nonnegative"},
		"send":     {cfg: Config{MaxSendMsgSize: -1}, err: "grpc: MaxSendMsgSize must be nonnegative"},
		"shutdown": {cfg: Config{ShutdownTimeout: -1}, err: "grpc: ShutdownTimeout must be nonnegative"},
		"tls":      {cfg: Config{TLS: &tls.Config{MinVersion: tls.VersionTLS11}}, err: "grpc: minimum TLS version"},
	} {
		t.Run(name, func(t *testing.T) {
			s := New(tc.cfg)
			err := boot.New(testApp{}, s).Build()
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("Build() = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Build() = %v", err)
			}
			if s.cfg.ShutdownTimeout != tc.shutdown {
				t.Errorf("ShutdownTimeout = %v, want %v", s.cfg.ShutdownTimeout, tc.shutdown)
			}
		})
	}
	err := boot.New(testApp{}, New(Config{MaxRecvMsgSize: -1, ShutdownTimeout: -1})).Build()
	if err == nil || !strings.Contains(err.Error(), "MaxRecvMsgSize") || !strings.Contains(err.Error(), "ShutdownTimeout") {
		t.Errorf("Build() = %v, want both field errors joined", err)
	}

	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	s := New(Config{TLS: tlsConfig})
	tlsConfig.MinVersion = tls.VersionTLS11
	if s.cfg.MaxConcurrentStreams != 250 {
		t.Errorf("default maximum streams = %d", s.cfg.MaxConcurrentStreams)
	}
	if err := boot.New(testApp{}, s).Build(); err != nil {
		t.Fatalf("Build used the caller's mutated config: %v", err)
	}
}

func TestMaxConcurrentStreamsOverride(t *testing.T) {
	s := New(Config{
		MaxConcurrentStreams: 1,
		ServerOptions:        []grpc.ServerOption{grpc.MaxConcurrentStreams(2)},
	})
	app := boot.New(testApp{}, s)
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	app.GRPC("test.Service/Work").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return core.NoOutput{}, nil
	})
	cc := connect(t, app, s)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	finished := make(chan error, 2)
	for range 2 {
		go func() { finished <- cc.Invoke(ctx, "/test.Service/Work", &emptypb.Empty{}, &emptypb.Empty{}) }()
	}
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("two calls could not run concurrently")
		}
	}
	close(release)
	for range 2 {
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
	}
}

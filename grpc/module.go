package grpc

import (
	"errors"
	"fmt"
	"math"
	"reflect"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
)

// The module adds the gRPC channel to every app built by origo.New or origo.Run in a
// program that imports this package, once an address is configured:
//
//	# .env
//	GRPC_ADDR=127.0.0.1:9090
//	GRPC_REFLECTION=true
//
// or, in the bootstrap, origo.Section[grpc.Config](cfg).Addr = "127.0.0.1:9090".
// Options that no variable covers, such as TLS and ServerOptions, are set the same
// way. Without an address the channel stays out of the app, and setting any other
// option fails at startup, since that is a configuration that does nothing.
var _ = origo.Register(origo.Module[Config, *Server]{
	Name: "grpc",
	// grpc-go reads these families itself (internal/envconfig, grpclog, xds,
	// alts, gcp/observability), from the .env file too after Env.Export.
	Foreign: []string{"GO_", "EXPERIMENTAL_", "XDS_", "ENABLE_", "ENFORCE_", "ALTS_", "GCP_", "RING_", "TEST_ONLY_"},
	Env: func(c *Config, env *origo.Env) {
		c.Addr = env.String("ADDR", c.Addr)
		c.Reflection = env.Bool("REFLECTION", c.Reflection)
		c.Health = env.Bool("HEALTH", c.Health)
		c.AllowUnknownFields = env.Bool("ALLOW_UNKNOWN_FIELDS", c.AllowUnknownFields)
		c.MaxRecvMsgSize = env.Int("MAX_RECV_MSG_SIZE", c.MaxRecvMsgSize)
		c.MaxSendMsgSize = env.Int("MAX_SEND_MSG_SIZE", c.MaxSendMsgSize)
		c.ShutdownTimeout = env.Duration("SHUTDOWN_TIMEOUT", c.ShutdownTimeout)
		if n := env.Int("MAX_CONCURRENT_STREAMS", int(c.MaxConcurrentStreams)); n < 0 || uint64(n) > math.MaxUint32 {
			c.envErr = fmt.Errorf("grpc: GRPC_MAX_CONCURRENT_STREAMS=%d is out of range", n)
		} else {
			c.MaxConcurrentStreams = uint32(n)
		}
	},
	Start: startModule,
	Channel: func(s *Server) core.Channel {
		if s == nil {
			return nil
		}
		return s
	},
})

func startModule(cfg Config) (*Server, error) {
	if cfg.envErr != nil {
		return nil, cfg.envErr
	}
	if cfg.Addr == "" {
		if !reflect.ValueOf(cfg).IsZero() {
			return nil, errors.New("grpc: options are set but Addr is empty; set GRPC_ADDR or Config.Addr to enable the gRPC channel")
		}
		return nil, nil
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return New(cfg), nil
}

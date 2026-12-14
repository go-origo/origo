package grpc

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

type pingOutput struct {
	OK bool `json:"ok" grpc:"field=1"`
}

func moduleOptions(env map[string]string) origo.Options[core.App] {
	return origo.Options[core.App]{
		Env: origo.NewEnv(env),
		Routes: func(a *core.App) {
			a.GRPC("test.v1.Ping/Ping").Command(func(context.Context, core.NoInput) (pingOutput, core.NoErrors) {
				return pingOutput{OK: true}, nil
			})
		},
	}
}

func TestModuleAddsChannelFromEnv(t *testing.T) {
	app, err := origo.New(moduleOptions(map[string]string{
		"GRPC_ADDR":                   "127.0.0.1:0",
		"GRPC_REFLECTION":             "true",
		"GRPC_MAX_CONCURRENT_STREAMS": "8",
		"GRPC_SHUTDOWN_TIMEOUT":       "2s",
	}))
	if err != nil {
		t.Fatal(err)
	}
	s, err := ServerOf(app)
	if err != nil {
		t.Fatal(err)
	}
	if s.cfg.Addr != "127.0.0.1:0" || !s.cfg.Reflection || s.cfg.MaxConcurrentStreams != 8 || s.cfg.ShutdownTimeout != 2*time.Second {
		t.Fatalf("config = %+v", s.cfg)
	}
	if _, err := Proto(app); err != nil {
		t.Fatal(err)
	}
}

func TestModuleAddsChannelFromSection(t *testing.T) {
	o := moduleOptions(nil)
	o.Configure = func(cfg *origo.Config, _ *origo.Env) {
		origo.Section[Config](cfg).Addr = "127.0.0.1:0"
	}
	app, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ServerOf(app); err != nil {
		t.Fatal(err)
	}
}

func TestModuleDormantWithoutAddr(t *testing.T) {
	app, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.Channel(channel.Key{}, "grpc"); err == nil {
		t.Fatal("an app without GRPC_ADDR has a gRPC channel")
	}
}

func TestModuleFailsAtStartup(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"options without addr": {map[string]string{"GRPC_REFLECTION": "true"}, "Addr is empty"},
		"streams out of range": {map[string]string{"GRPC_ADDR": "127.0.0.1:0", "GRPC_MAX_CONCURRENT_STREAMS": "-1"}, "GRPC_MAX_CONCURRENT_STREAMS=-1 is out of range"},
		"negative size":        {map[string]string{"GRPC_ADDR": "127.0.0.1:0", "GRPC_MAX_RECV_MSG_SIZE": "-1"}, "MaxRecvMsgSize must be nonnegative"},
		"bad bool":             {map[string]string{"GRPC_ADDR": "127.0.0.1:0", "GRPC_HEALTH": "maybe"}, "GRPC_HEALTH"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := origo.New(moduleOptions(tc.env)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("New = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

func TestModuleConflictsWithExplicitChannel(t *testing.T) {
	o := moduleOptions(map[string]string{"GRPC_ADDR": "127.0.0.1:0"})
	o.Config.Channels = []core.Channel{New(Config{})}
	if _, err := origo.New(o); err == nil {
		t.Fatal("New with GRPC_ADDR and grpc.New in Config.Channels succeeded")
	}
}

func TestModuleAllowsGRPCGoVarsInDotEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	body := "GRPC_ADDR=127.0.0.1:0\n"
	for _, name := range grpcGoVars {
		body += name + "=1\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	o := moduleOptions(nil)
	o.Env = origo.ReadEnvFile(path)
	if _, err := origo.New(o); err != nil {
		t.Fatalf("New = %v; grpc-go reads these variables itself (after Env.Export)", err)
	}
	if err := os.WriteFile(path, []byte(body+"GRPC_ADRR=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o.Env = origo.ReadEnvFile(path)
	if _, err := origo.New(o); err == nil || !strings.Contains(err.Error(), "GRPC_ADRR") {
		t.Fatalf("New = %v, want the misspelled GRPC_ADRR rejected", err)
	}
}

// grpcGoVars samples grpc-go's own variables, one per family it reads
// (internal/envconfig, grpclog, xds, alts, gcp observability).
var grpcGoVars = []string{
	"GRPC_GO_LOG_SEVERITY_LEVEL",
	"GRPC_GO_LOG_VERBOSITY_LEVEL",
	"GRPC_GO_LOG_FORMATTER",
	"GRPC_GO_IGNORE_TXT_ERRORS",
	"GRPC_EXPERIMENTAL_XDS_SNI",
	"GRPC_XDS_BOOTSTRAP",
	"GRPC_ENABLE_TXT_SERVICE_CONFIG",
	"GRPC_ENFORCE_ALPN_ENABLED",
	"GRPC_ALTS_MAX_CONCURRENT_HANDSHAKES",
	"GRPC_GCP_OBSERVABILITY_CONFIG",
	"GRPC_RING_HASH_CAP",
	"GRPC_TEST_ONLY_GOOGLE_C2P_RESOLVER_TRAFFIC_DIRECTOR_URI",
}

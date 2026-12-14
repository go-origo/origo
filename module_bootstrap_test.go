package origo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
)

type relayConfig struct{ On bool }

type relayChannel struct{ attached *bool }

func (relayChannel) Name() string { return "relay" }
func (r relayChannel) Attach(channel.Key, *core.Built) error {
	*r.attached = true
	return nil
}

// relayModule adds its channel only when switched on, like origo/grpc without an address.
var _ = Register(Module[relayConfig, *relayChannel]{
	Name:    "relay",
	Foreign: []string{"LIB_"},
	Env:     func(c *relayConfig, env *Env) { c.On = env.Bool("ON", c.On) },
	Start: func(c relayConfig) (*relayChannel, error) {
		if !c.On {
			return nil, nil
		}
		return &relayChannel{attached: new(bool)}, nil
	},
	Channel: func(r *relayChannel) core.Channel {
		if r == nil {
			return nil
		}
		return r
	},
})

func TestModuleChannel(t *testing.T) {
	o := Options[core.App]{Env: NewEnv(map[string]string{"RELAY_ON": "true"})}
	a, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := a.Channel(channel.Key{}, "relay")
	if err != nil {
		t.Fatalf("Channel(relay) = %v", err)
	}
	if r := ch.(*relayChannel); !*r.attached {
		t.Fatal("the module's channel was not attached")
	}

	o.Env = NewEnv(nil)
	a, err = New(o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Channel(channel.Key{}, "relay"); err == nil {
		t.Fatal("a module whose Channel returns nil added a channel")
	}
}

func TestModuleChannelConflictsWithConfigChannels(t *testing.T) {
	o := Options[core.App]{
		Env:    NewEnv(map[string]string{"RELAY_ON": "true"}),
		Config: Config{Channels: []core.Channel{relayChannel{attached: new(bool)}}},
	}
	if _, err := New(o); err == nil {
		t.Fatal("New with the module's channel also in Config.Channels succeeded")
	}
}

func writeDotEnv(t *testing.T, body string) *Env {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return ReadEnvFile(path)
}

func TestModuleRejectsUnreadDotEnvVars(t *testing.T) {
	env := writeDotEnv(t, "COUNTER_STAR=4\nCOUNTER_STEP=2\nRELAY_OM=1\n")
	_, _, err := newCounterApp(t, Options[core.App]{Env: env})
	if err == nil {
		t.Fatal("New accepted misspelled module variables")
	}
	for _, want := range []string{
		"origo: .env COUNTER_STAR: the counter module has no such variable (it reads COUNTER_START, COUNTER_STEP)",
		"origo: .env RELAY_OM: the relay module has no such variable (it reads RELAY_ON)",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v\nwant it to contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "COUNTER_STEP:") {
		t.Errorf("error = %v, names a variable the module reads", err)
	}
}

func TestModuleForeignDotEnvVars(t *testing.T) {
	if _, _, err := newCounterApp(t, Options[core.App]{Env: writeDotEnv(t, "RELAY_LIB_LOG=debug\n")}); err != nil {
		t.Fatalf("New = %v; RELAY_LIB_ is foreign to the relay module", err)
	}
	if _, _, err := newCounterApp(t, Options[core.App]{Env: writeDotEnv(t, "RELAY_LIBLOG=debug\n")}); err == nil {
		t.Fatal("New accepted RELAY_LIBLOG, which is outside the foreign prefix RELAY_LIB_")
	}
}

func TestModuleUnreadDotEnvVarsRespectPrefixAndConfigure(t *testing.T) {
	env := writeDotEnv(t, "APP_COUNTER_START=3\nAPP_COUNTER_EXTRA=x\nCOUNTER_OTHER=ignored\n")
	o := Options[core.App]{Env: env, EnvPrefix: "APP_", Configure: func(_ *Config, env *Env) {
		env.String("APP_COUNTER_EXTRA", "")
	}}
	if _, _, err := newCounterApp(t, o); err != nil {
		t.Fatalf("New = %v; COUNTER_OTHER lacks the prefix and Configure read APP_COUNTER_EXTRA", err)
	}
}

func TestModuleIgnoresUnreadProcessVars(t *testing.T) {
	t.Setenv("COUNTER_FROM_SHELL", "1")
	if _, _, err := newCounterApp(t, Options[core.App]{Env: writeDotEnv(t, "")}); err != nil {
		t.Fatalf("New = %v; process variables are shared with other programs", err)
	}
}

func TestAppOf(t *testing.T) {
	var got AppConfig
	var cmd *core.Command[core.NoInput, core.NoOutput]
	_, err := New(Options[core.App]{
		Env:    NewEnv(map[string]string{"APP_VERSION": "2.0.0"}),
		Config: Config{App: AppConfig{Name: "todos", Version: "1.0.0"}},
		Routes: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				var err error
				got, err = AppOf(ctx)
				if err != nil {
					t.Error(err)
				}
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
	if got.Name != "todos" || got.Version != "2.0.0" {
		t.Fatalf("AppOf = %+v, want todos 2.0.0 (APP_VERSION wins)", got)
	}
	if _, err := AppOf(context.Background()); err == nil {
		t.Fatal("AppOf(Background) succeeded")
	}
}

type CounterCheck[S any] struct{ core.Ext[S] }

// setupStart is the counter Start that CounterCheck saw in its last Setup.
var setupStart int

func (*CounterCheck[S]) Setup(app *core.App) error {
	c, err := counterModule.Of(app)
	if err != nil {
		return err
	}
	setupStart = c.cfg.Start
	return nil
}

type checkedApp struct {
	core.Core[checkedApp]
	CounterCheck[checkedApp]
}

func TestRegisteredOfInSetup(t *testing.T) {
	setupStart = 0
	if _, err := New(Options[checkedApp]{Env: NewEnv(map[string]string{"COUNTER_START": "9"})}); err != nil {
		t.Fatal(err)
	}
	if setupStart != 9 {
		t.Fatalf("Setup saw Start = %d, want 9", setupStart)
	}
	if _, err := counterModule.Of(boot.New(core.App{})); err == nil {
		t.Fatal("Of on an app without module values succeeded")
	}
}

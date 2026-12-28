package origo

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
)

func writeDotEnv(t *testing.T, body string) *Env {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return ReadEnvFile(path)
}

func TestModuleRejectsUnreadDotEnvVars(t *testing.T) {
	env := writeDotEnv(t, "COUNTER_STAR=4\nCOUNTER_STEP=2\nCOUNTER_SETP=3\n")
	_, _, err := newCounterApp(t, Options[core.App]{Env: env})
	if err == nil {
		t.Fatal("New accepted misspelled module variables")
	}
	for _, want := range []string{
		"origo: .env COUNTER_STAR: the counter module has no such variable (it reads COUNTER_START, COUNTER_STEP)",
		"origo: .env COUNTER_SETP: the counter module has no such variable (it reads COUNTER_START, COUNTER_STEP)",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v\nwant it to contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "COUNTER_STEP:") {
		t.Errorf("error = %v, names a variable the module reads", err)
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
	if from, err := counterModule.From(app.AppContext(channel.Key{}, context.Background())); err != nil || from != c {
		return fmt.Errorf("From(AppContext) = %v, %v", from, err)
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

type derivedConfig struct{ Name, Env string }

var derivedModule = Register(Module[derivedConfig, derivedConfig]{
	Name: "derived",
	Env:  func(c *derivedConfig, env *Env) { c.Name = env.String("NAME", c.Name) },
	Defaults: func(c *derivedConfig, app AppConfig) {
		c.Name = cmp.Or(c.Name, app.Name)
		c.Env = app.Env
	},
	Validate: func(c derivedConfig) error {
		if c.Env == "broken" {
			return errors.New("not in this environment")
		}
		return nil
	},
	Start: func(c derivedConfig) (derivedConfig, error) { return c, nil },
})

func TestModuleDefaultsBeforeValidate(t *testing.T) {
	configure := func(cfg *Config, _ *Env) { cfg.App.Env = strings.ToLower(cfg.App.Env) }
	for _, tc := range []struct {
		name string
		env  map[string]string
		want derivedConfig
	}{
		{"from the app, after Configure", map[string]string{"APP_ENV": "LOCAL"}, derivedConfig{"todos", "local"}},
		{"the variable wins", map[string]string{"DERIVED_NAME": "mine"}, derivedConfig{Name: "mine"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := New(Options[core.App]{
				Env: NewEnv(tc.env), Config: Config{App: AppConfig{Name: "todos"}}, Configure: configure,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got, err := derivedModule.Of(a); err != nil || got != tc.want {
				t.Fatalf("configuration = %+v, %v, want %+v", got, err, tc.want)
			}
		})
	}
	_, err := New(Options[core.App]{Env: NewEnv(map[string]string{"APP_ENV": "broken"})})
	if err == nil || !strings.Contains(err.Error(), "origo: derived: not in this environment") {
		t.Fatalf("New = %v, want Validate to see what Defaults set", err)
	}
}

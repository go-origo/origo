package origo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/web"
)

type counterConfig struct {
	Start int
	Step  int
}

type counter struct {
	cfg      counterConfig
	reported []error
}

// counterModule is registered for every app this package's tests build.
var counterModule = Register(Module[counterConfig, *counter]{
	Name:    "counter",
	Default: counterConfig{Start: 1, Step: 1},
	Env: func(c *counterConfig, env *Env) {
		c.Start = env.Int("START", c.Start)
		c.Step = env.Int("STEP", c.Step)
	},
	Start: func(c counterConfig) (*counter, error) {
		if c.Step <= 0 {
			return nil, errors.New("Step must be positive")
		}
		return &counter{cfg: c}, nil
	},
	Describe: func(c *counter) string { return fmt.Sprintf("step %d", c.cfg.Step) },
	Report: func(c *counter) func(context.Context, error) {
		return func(_ context.Context, err error) { c.reported = append(c.reported, err) }
	},
})

func readCounter(ctx context.Context, _ core.NoInput) (counterConfig, core.NoErrors) {
	c, err := counterModule.From(ctx)
	if err != nil {
		panic(err)
	}
	return c.cfg, nil
}

func newCounterApp(t *testing.T, o Options[core.App]) (*core.App, *core.Command[core.NoInput, counterConfig], error) {
	t.Helper()
	var cmd *core.Command[core.NoInput, counterConfig]
	o.Channels = append(o.Channels, cli.New(cli.Config{Out: io.Discard}))
	o.Channels = append(o.Channels, web.New(web.Config{}))
	o.Routes = func(a *core.App) { cmd = a.HTTP("GET /count").CLI("count").Command(readCounter) }
	a, err := New(o)
	return a, cmd, err
}

func TestModuleFromOverHTTP(t *testing.T) {
	a, _, err := newCounterApp(t, Options[core.App]{Env: NewEnv(map[string]string{"COUNTER_START": "4"})})
	if err != nil {
		t.Fatal(err)
	}
	h, err := web.Handler(a)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/count", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"Start":4`) {
		t.Fatalf("GET /count = %d %s", rec.Code, rec.Body)
	}
}

func TestModuleConfiguredFromDefaultEnvAndConfigure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		env       map[string]string
		prefix    string
		configure func(*Config, *Env)
		want      counterConfig
	}{
		{"defaults", nil, "", nil, counterConfig{Start: 1, Step: 1}},
		{"env", map[string]string{"COUNTER_START": "5"}, "", nil, counterConfig{Start: 5, Step: 1}},
		{"env prefix", map[string]string{"APP_COUNTER_STEP": "3", "COUNTER_STEP": "9"}, "APP_", nil, counterConfig{Start: 1, Step: 3}},
		{"configure wins", map[string]string{"COUNTER_START": "5"}, "", func(cfg *Config, _ *Env) {
			Section[counterConfig](cfg).Start++
		}, counterConfig{Start: 6, Step: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, cmd, err := newCounterApp(t, Options[core.App]{Env: NewEnv(tc.env), EnvPrefix: tc.prefix, Configure: tc.configure})
			if err != nil {
				t.Fatal(err)
			}
			got, err := cmd.Call(t.Context(), core.NoInput{})
			if err != nil || got != tc.want {
				t.Fatalf("Call = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestModuleFailsAtStartup(t *testing.T) {
	for name, tc := range map[string]struct {
		o    Options[core.App]
		want string
	}{
		"bad env":    {Options[core.App]{Env: NewEnv(map[string]string{"COUNTER_STEP": "two"})}, "COUNTER_STEP"},
		"bad config": {Options[core.App]{Env: NewEnv(map[string]string{"COUNTER_STEP": "0"})}, "origo: counter: Step must be positive"},
		"unknown section": {Options[core.App]{Env: NewEnv(nil), Configure: func(cfg *Config, _ *Env) {
			Section[struct{ X int }](cfg).X = 1
		}}, "no module uses this configuration type"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := newCounterApp(t, tc.o); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("New = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

// readerConfig depends on the configuration of another module.
type readerConfig struct {
	step    int
	unknown bool
}

func (c *readerConfig) ReadConfig(_ channel.Key, of func(reflect.Type) any) {
	c.step = of(reflect.TypeFor[counterConfig]()).(*counterConfig).Step
	c.unknown = of(reflect.TypeFor[string]()) == nil
}

var _ = Register(Module[readerConfig, readerConfig]{
	Name: "reader",
	Validate: func(c readerConfig) error {
		if c.step == 13 || !c.unknown {
			return errors.New("it refuses this step of counter")
		}
		return nil
	},
	Start: func(c readerConfig) (readerConfig, error) { return c, nil },
})

func TestModuleReadsAnotherConfig(t *testing.T) {
	for step, want := range map[string]string{"12": "", "13": "origo: reader: it refuses this step"} {
		o := Options[core.App]{Env: NewEnv(map[string]string{"COUNTER_STEP": "1"}), Configure: func(cfg *Config, _ *Env) {
			Section[counterConfig](cfg).Step, _ = strconv.Atoi(step) // the final value counts
		}}
		if _, _, err := newCounterApp(t, o); (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("New with step %s = %v, want %q", step, err, want)
		}
	}
}

func TestMigrationsNeedTheirPackage(t *testing.T) {
	o := Options[core.App]{Env: NewEnv(nil), Config: Config{Migrations: []Migration{}}}
	if _, err := New(o); err == nil || !strings.Contains(err.Error(), "import github.com/go-origo/origo/database/migrate") {
		t.Fatalf("New = %v, want an error that names the import", err)
	}
}

func TestModuleStatePerApp(t *testing.T) {
	_, five, err := newCounterApp(t, Options[core.App]{Env: NewEnv(map[string]string{"COUNTER_START": "5"})})
	if err != nil {
		t.Fatal(err)
	}
	_, seven, err := newCounterApp(t, Options[core.App]{Env: NewEnv(map[string]string{"COUNTER_START": "7"})})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := five.Call(t.Context(), core.NoInput{})
	b, _ := seven.Call(t.Context(), core.NoInput{})
	if a.Start != 5 || b.Start != 7 {
		t.Fatalf("starts = %d, %d; want 5, 7", a.Start, b.Start)
	}
}

func TestModuleFromOutsideInvocation(t *testing.T) {
	if _, err := counterModule.From(context.Background()); err == nil || !strings.Contains(err.Error(), "origo: counter:") {
		t.Fatalf("From(Background) = %v, want an error", err)
	}
}

func TestModuleReceivesReports(t *testing.T) {
	broken := errors.New("disk is full")
	var state *counter
	var order []string
	a, err := New(Options[core.App]{
		Env: NewEnv(nil),
		Config: Config{Channels: []core.Channel{cli.New(cli.Config{Out: io.Discard})}, Errors: Errors{Report: func(context.Context, error) {
			order = append(order, fmt.Sprint("config before ", len(state.reported), " in the module"))
			panic("only logged")
		}}},
		Routes: func(a *core.App) {
			a.CLI("fail").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				state, _ = counterModule.From(ctx)
				return core.NoOutput{}, broken
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Exec(t.Context(), "fail"); err == nil {
		t.Fatal("the command did not fail")
	}
	if len(state.reported) != 1 || !errors.Is(state.reported[0], broken) || len(order) != 1 || order[0] != "config before 0 in the module" {
		t.Errorf("the module got %v after %q, want the error once, after Config.Errors.Report", state.reported, order)
	}
}

func TestRegisterRejectsBadModules(t *testing.T) {
	for name, register := range map[string]func(){
		"bad name":    func() { Register(Module[struct{ A int }, int]{Name: "Bad-Name", Start: startZero[struct{ A int }]}) },
		"no start":    func() { Register(Module[struct{ B int }, int]{Name: "nostart"}) },
		"repeated":    func() { Register(Module[struct{ C int }, int]{Name: "counter", Start: startZero[struct{ C int }]}) },
		"shared type": func() { Register(Module[counterConfig, int]{Name: "other", Start: startZero[counterConfig]}) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("Register did not panic")
				}
			}()
			register()
		})
	}
}

func startZero[C any](C) (int, error) { return 0, nil }

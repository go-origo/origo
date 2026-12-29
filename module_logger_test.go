package origo

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/web"
)

// Two modules that set a logger only in the tests of this file.
type (
	loggerConfig struct {
		Out        io.Writer
		Life       *lifeLog
		Middleware func(http.Handler) http.Handler
	}
	otherLoggerConfig struct{ Out io.Writer }
)

func textLogger(w io.Writer) *slog.Logger {
	if w == nil {
		return nil
	}
	return slog.New(slog.NewTextHandler(w, nil)).With("from", "module")
}

var (
	_ = Register(Module[loggerConfig, loggerConfig]{
		Name:       "loggera",
		Start:      func(c loggerConfig) (loggerConfig, error) { return c, nil },
		Logger:     func(c loggerConfig) *slog.Logger { return textLogger(c.Out) },
		Middleware: func(c loggerConfig) func(http.Handler) http.Handler { return c.Middleware },
		Stop: func(_ context.Context, c loggerConfig) error {
			c.Life.add("stop logger")
			return nil
		},
	})
	_ = Register(Module[otherLoggerConfig, otherLoggerConfig]{
		Name:   "loggerb",
		Start:  func(c otherLoggerConfig) (otherLoggerConfig, error) { return c, nil },
		Logger: func(c otherLoggerConfig) *slog.Logger { return textLogger(c.Out) },
	})
)

func TestNewKeepsTheDefaultLogger(t *testing.T) {
	before := slog.Default()
	log := &lifeLog{}
	o := lifeOptions(log, nil)
	configure := o.Configure
	o.Configure = func(cfg *Config, env *Env) {
		configure(cfg, env)
		*Section[loggerConfig](cfg) = loggerConfig{Out: io.Discard, Life: log}
	}
	a, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	if slog.Default() != before {
		t.Error("New changed slog.Default")
	}
	if err := a.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := log.get(); got[len(got)-1] != "stop logger" {
		t.Errorf("calls = %v, want the logger's module to stop last", got)
	}
}

// The middleware of the logger's module also sees what the app's own answers.
func TestLoggerMiddlewareIsOutermost(t *testing.T) {
	var order []string
	named := func(name string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				order = append(order, name)
				next.ServeHTTP(w, r)
			})
		}
	}
	a, err := New(Options[core.App]{
		Env:    NewEnv(nil),
		Config: Config{Channels: []core.Channel{web.New(web.Config{Middleware: []func(http.Handler) http.Handler{named("app")}})}},
		Configure: func(cfg *Config, _ *Env) {
			*Section[loggerConfig](cfg) = loggerConfig{Out: io.Discard, Life: &lifeLog{}, Middleware: named("logger")}
			Section[taggedConfig](cfg).Tag = "v1"
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := web.Handler(a)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	order = append(order, rec.Header().Values("X-Order")...)
	if want := []string{"logger", "app", "module"}; !slices.Equal(order, want) {
		t.Errorf("order = %v, want %v", order, want)
	}
}

func TestTwoLoggersFail(t *testing.T) {
	_, err := New(Options[core.App]{Env: NewEnv(nil), Configure: func(cfg *Config, _ *Env) {
		Section[loggerConfig](cfg).Out = io.Discard
		Section[otherLoggerConfig](cfg).Out = io.Discard
	}})
	if err == nil || !strings.Contains(err.Error(), "loggerb: loggera already sets the default logger") {
		t.Fatalf("New = %v", err)
	}
}

// TestRunSetsTheLogger runs Run in a child process, because Run exits.
func TestRunSetsTheLogger(t *testing.T) {
	if os.Getenv("ORIGO_TEST_RUN") == "1" {
		os.Args = append(os.Args[:1], os.Args[slices.Index(os.Args, "--")+1:]...)
		Run(Options[core.App]{
			Env:       NewEnv(nil),
			Config:    Config{Channels: []core.Channel{cli.New(cli.Config{})}},
			Configure: func(cfg *Config, _ *Env) { Section[loggerConfig](cfg).Out = os.Stderr },
			Register: func(app *core.App) {
				slog.Info("in routes")
				app.CLI("work").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
					slog.InfoContext(ctx, "in the command")
					return core.NoOutput{}, nil
				})
			},
		})
		return
	}
	for _, args := range [][]string{{"work"}, {"command:call", "work"}} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], append([]string{"-test.run=^TestRunSetsTheLogger$", "--"}, args...)...)
		cmd.Env = append(os.Environ(), "ORIGO_TEST_RUN=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		for _, want := range []string{`msg="in routes" from=module`, `msg="in the command" from=module`} {
			if !strings.Contains(string(out), want) {
				t.Errorf("%v: no %s in\n%s", args, want, out)
			}
		}
	}
}

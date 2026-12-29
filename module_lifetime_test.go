package origo

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
)

// lifeLog records Start and Stop calls of the lifetime test modules. Apps that
// do not set it, such as the other tests in this package, record nothing.
type lifeLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *lifeLog) add(s string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.calls = append(l.calls, s)
	l.mu.Unlock()
}

func (l *lifeLog) get() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.calls)
}

type lifeConfig struct {
	Log        *lifeLog
	FailStart  bool
	FailStop   error
	PanicStart bool
	PanicStop  bool
	// DeployMessage is what the module's Deploy reports, if anything.
	DeployMessage string
	// UsesMessage is what the module's Uses returns.
	UsesMessage string
	// Invalid is the error the module's Validate returns, if anything.
	Invalid string
}

type lifeState struct {
	name    string
	cfg     lifeConfig
	stopped bool
}

type lifeAConfig struct{ lifeConfig }
type lifeBConfig struct{ lifeConfig }

func lifeModule[C any](name string, get func(C) lifeConfig) *Registered[C, *lifeState] {
	return Register(Module[C, *lifeState]{
		Name: name,
		Validate: func(c C) error {
			if m := get(c).Invalid; m != "" {
				return errors.New(m)
			}
			return nil
		},
		Start: func(c C) (*lifeState, error) {
			cfg := get(c)
			if cfg.FailStart {
				return nil, errors.New("start failed")
			}
			if cfg.PanicStart {
				panic("start panicked")
			}
			cfg.Log.add("start " + name)
			return &lifeState{name: name, cfg: cfg}, nil
		},
		Deploy: func(c C) []string {
			if m := get(c).DeployMessage; m != "" {
				return []string{m}
			}
			return nil
		},
		Uses: func(c C) string { return get(c).UsesMessage },
		Stop: func(_ context.Context, s *lifeState) error {
			s.cfg.Log.add("stop " + name)
			s.stopped = true
			if s.cfg.PanicStop {
				panic("stop panicked")
			}
			return s.cfg.FailStop
		},
	})
}

var (
	lifeA = lifeModule("lifea", func(c lifeAConfig) lifeConfig { return c.lifeConfig })
	_     = lifeModule("lifeb", func(c lifeBConfig) lifeConfig { return c.lifeConfig })
)

func lifeOptions(log *lifeLog, set func(a, b *lifeConfig)) Options[core.App] {
	return Options[core.App]{
		Env: NewEnv(nil),
		Configure: func(cfg *Config, _ *Env) {
			a, b := &Section[lifeAConfig](cfg).lifeConfig, &Section[lifeBConfig](cfg).lifeConfig
			a.Log, b.Log = log, log
			if set != nil {
				set(a, b)
			}
		},
	}
}

func TestModuleStopReverseOnBuildFailure(t *testing.T) {
	log := &lifeLog{}
	o := lifeOptions(log, nil)
	o.Register = func(a *core.App) { a.HTTP("GET /x") } // unclosed chain fails Build
	if _, err := New(o); err == nil {
		t.Fatal("New succeeded, want a Build error")
	}
	want := []string{"start lifea", "start lifeb", "stop lifeb", "stop lifea"}
	if got := log.get(); !slices.Equal(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
}

func TestModuleStopOnStartFailure(t *testing.T) {
	log := &lifeLog{}
	_, err := New(lifeOptions(log, func(_, b *lifeConfig) { b.FailStart = true }))
	if err == nil {
		t.Fatal("New succeeded")
	}
	if got, want := log.get(), []string{"start lifea", "stop lifea"}; !slices.Equal(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
}

func TestModuleStopOnRoutesPanic(t *testing.T) {
	log := &lifeLog{}
	o := lifeOptions(log, nil)
	sentinel := errors.New("routes panic")
	o.Register = func(*core.App) { panic(sentinel) }
	func() {
		defer func() {
			if p := recover(); p != sentinel {
				t.Fatalf("recover = %v, want the Register panic", p)
			}
		}()
		_, _ = New(o)
	}()
	if got, want := log.get(), []string{"start lifea", "start lifeb", "stop lifeb", "stop lifea"}; !slices.Equal(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
}

func TestModuleCloseOnceAndConcurrent(t *testing.T) {
	log := &lifeLog{}
	stopErr := errors.New("stop failed")
	a, err := New(lifeOptions(log, func(a, _ *lifeConfig) { a.FailStop = stopErr }))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() { errs[i] = a.Close(t.Context()) })
	}
	wg.Wait()
	for _, err := range append(errs, a.Close(t.Context())) {
		if !errors.Is(err, stopErr) {
			t.Fatalf("Close = %v, want %v", err, stopErr)
		}
	}
	if got, want := log.get(), []string{"start lifea", "start lifeb", "stop lifeb", "stop lifea"}; !slices.Equal(got, want) {
		t.Fatalf("calls = %v, want %v (every Stop once, even after a failure)", got, want)
	}
}

func TestModuleLiveAcrossExecUntilClose(t *testing.T) {
	log := &lifeLog{}
	o := lifeOptions(log, nil)
	o.Channels = append(o.Channels, cli.New(cli.Config{Out: io.Discard}))
	var seen []bool
	o.Register = func(a *core.App) {
		a.CLI("probe").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			s, err := lifeA.From(ctx)
			if err != nil {
				panic(err)
			}
			seen = append(seen, s.stopped)
			return core.NoOutput{}, nil
		})
	}
	a, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := a.Exec(t.Context(), "probe"); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(seen, []bool{false, false}) {
		t.Fatalf("stopped during Exec = %v, want live state both times", seen)
	}
	if err := a.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := log.get(); len(got) != 4 {
		t.Fatalf("calls = %v", got)
	}
}

func TestModuleTwoAppsStopIndependently(t *testing.T) {
	l1, l2 := &lifeLog{}, &lifeLog{}
	a1, err := New(lifeOptions(l1, nil))
	if err != nil {
		t.Fatal(err)
	}
	a2, err := New(lifeOptions(l2, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := a1.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := l2.get(); len(got) != 2 {
		t.Fatalf("closing one app touched the other: %v", got)
	}
	_ = a2.Close(t.Context())
}

func TestModuleStopPanicReachesEveryCaller(t *testing.T) {
	c := &closer{}
	var ran []int
	c.stops = []func(context.Context) error{
		func(context.Context) error { ran = append(ran, 0); return nil },
		func(context.Context) error { ran = append(ran, 1); panic("boom") },
	}
	for range 2 {
		func() {
			defer func() {
				if p := recover(); p != "boom" {
					t.Fatalf("recover = %v", p)
				}
			}()
			_ = c.close(t.Context())
		}()
	}
	if !slices.Equal(ran, []int{1, 0}) {
		t.Fatalf("ran = %v, want both stops once in reverse order", ran)
	}
}

// recoverNew runs New and returns what it panicked with.
func recoverNew(o Options[core.App]) (p any) {
	defer func() { p = recover() }()
	_, _ = New(o)
	return nil
}

func TestModuleStopOnStartPanic(t *testing.T) { // M7
	log := &lifeLog{}
	if p := recoverNew(lifeOptions(log, func(_, b *lifeConfig) { b.PanicStart = true })); p != "start panicked" {
		t.Fatalf("recover = %v", p)
	}
	if got, want := log.get(), []string{"start lifea", "stop lifea"}; !slices.Equal(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
}

func TestModuleStopOnBuildPanic(t *testing.T) { // M7
	log := &lifeLog{}
	o := lifeOptions(log, nil)
	o.Register = func(a *core.App) {
		a.OnBuild(func(*core.Info) error { panic("build panicked") })
		a.Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
	}
	// core.Build turns a hook panic into its error; the modules stop either way.
	if _, err := New(o); err == nil || !strings.Contains(err.Error(), "build panicked") {
		t.Fatalf("New = %v", err)
	}
	if got, want := log.get(), []string{"start lifea", "start lifeb", "stop lifeb", "stop lifea"}; !slices.Equal(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
}

func TestModuleStopPanicKeepsStartError(t *testing.T) { // M7
	log := &lifeLog{}
	_, err := New(lifeOptions(log, func(a, b *lifeConfig) { a.PanicStop, b.FailStart = true, true }))
	if err == nil || !strings.Contains(err.Error(), "start failed") || !strings.Contains(err.Error(), "stop panicked") {
		t.Fatalf("New = %v", err)
	}
}

func TestModuleValidateBeforeAnyStart(t *testing.T) {
	log := &lifeLog{}
	_, err := New(lifeOptions(log, func(_, b *lifeConfig) { b.Invalid = "Size must be positive" }))
	if err == nil || !strings.Contains(err.Error(), "origo: lifeb: Size must be positive") {
		t.Fatalf("New = %v, want lifeb's Validate error", err)
	}
	if got := log.get(); len(got) != 0 {
		t.Fatalf("calls = %v, want none: no Start once a Validate fails", got)
	}
}

func TestEnvAndDeployCheckReportValidate(t *testing.T) {
	for _, cmd := range []string{"env:check", "deploy:check"} {
		t.Run(cmd, func(t *testing.T) {
			log := &lifeLog{}
			o := lifeOptions(log, func(a, _ *lifeConfig) { a.Invalid = "Size must be positive" })
			_, code, out, errOut := runBuiltin(t, o, cmd, "--json")
			if code != 1 || !strings.Contains(out, "origo: lifea: Size must be positive") {
				t.Fatalf("exit %d: %s%s", code, out, errOut)
			}
			if got := log.get(); len(got) != 0 {
				t.Fatalf("%s called %v", cmd, got)
			}
		})
	}
}

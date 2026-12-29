package origo

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/job"
)

type setupConfig struct {
	Log *lifeLog
	Do  func(app *core.App) error
}

var _ = Register(Module[setupConfig, setupConfig]{
	Name:  "setup",
	Start: func(c setupConfig) (setupConfig, error) { return c, nil },
	Setup: func(app *core.App, c setupConfig) error {
		c.Log.add("module")
		if c.Do == nil {
			return nil
		}
		return c.Do(app)
	},
	Stop: func(_ context.Context, c setupConfig) error { c.Log.add("stop"); return nil },
})

type setupExt[S any] struct {
	core.Ext[S]
	log *lifeLog
}

func (e *setupExt[S]) Setup(*core.App) error { e.log.add("extension"); return nil }

type setupApp struct {
	core.Core[setupApp]
	Ext setupExt[setupApp]
}

func setupOptions(log *lifeLog, out *bytes.Buffer, do func(*core.App) error) Options[setupApp] {
	return Options[setupApp]{
		App:    setupApp{Ext: setupExt[setupApp]{log: log}},
		Env:    NewEnv(nil),
		Config: Config{Name: "shop", Channels: []core.Channel{cli.New(cli.Config{Out: out})}},
		Configure: func(cfg *Config, _ *Env) {
			*Section[setupConfig](cfg) = setupConfig{Log: log, Do: do}
		},
		Register: func(*setupApp) { log.add("routes") },
	}
}

func TestModuleSetupBindsCommands(t *testing.T) {
	log, out := &lifeLog{}, &bytes.Buffer{}
	a, err := New(setupOptions(log, out, func(app *core.App) error {
		if !app.HasChannel(channel.Key{}, "cli") || app.HasChannel(channel.Key{}, "queue") {
			t.Error("HasChannel does not follow Config")
		}
		if c, err := AppOf(app.AppContext(channel.Key{}, context.Background())); err != nil || c.Name != "shop" {
			t.Errorf("AppOf in Setup = %+v, %v", c, err)
		}
		if app.Build() == nil {
			t.Error("Build inside Setup succeeded")
		}
		if chain, err := job.Bind(app, "setup.deliver", job.Options{Attempts: 1}); chain != nil || err != nil {
			t.Errorf("Bind without the queue channel = %v, %v", chain, err)
		}
		app.CLI("setup:hello").Command(func(context.Context, core.NoInput) (string, core.NoErrors) { return "hello", nil })
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := log.get(), []string{"extension", "module", "routes"}; !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
	if err := a.Exec(t.Context(), "setup:hello"); err != nil || !strings.Contains(out.String(), "hello") {
		t.Errorf("setup:hello printed %q, %v", out, err)
	}
	if err := job.Dispatch(t.Context(), "setup.deliver", nil, 0); err == nil || !strings.Contains(err.Error(), "no queue channel") {
		t.Errorf("Dispatch without the queue module = %v", err)
	}
}

// oldQueue is the queue channel of an origo/queue that does not set job.Bind.
type oldQueue struct{}

func (oldQueue) Name() string                          { return "queue" }
func (oldQueue) Attach(channel.Key, *core.Built) error { return nil }

func TestModuleJobWithAnOldQueue(t *testing.T) {
	o := setupOptions(&lifeLog{}, &bytes.Buffer{}, func(app *core.App) error {
		chain, err := job.Bind(app, "setup.deliver", job.Options{Attempts: 1})
		if chain != nil {
			t.Error("Bind made a job")
		}
		return err
	})
	o.Channels = []core.Channel{oldQueue{}}
	if _, err := New(o); err == nil || !strings.Contains(err.Error(), `origo: setup: setup: the app has a queue channel, but its origo/queue is too old to run the job "setup.deliver"`) {
		t.Errorf("New = %v", err)
	}
}

func TestModuleSetupFails(t *testing.T) {
	log, failed := &lifeLog{}, errors.New("failed")
	_, err := New(setupOptions(log, &bytes.Buffer{}, func(*core.App) error { return failed }))
	if !errors.Is(err, failed) || !strings.Contains(err.Error(), "origo: setup: setup: failed") {
		t.Fatalf("New = %v", err)
	}
	if got := log.get(); !slices.Contains(got, "stop") {
		t.Errorf("calls = %v, want the module stopped", got)
	}
}

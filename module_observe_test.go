package origo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/observe"
	"github.com/go-origo/origo/web"
)

// tagObserver writes its tag and the operations to the log of its app.
type tagObserver struct {
	tag string
	log *[]string
}

func (o tagObserver) Start(ctx context.Context, op *observe.Op) context.Context {
	*o.log = append(*o.log, o.tag+"> "+op.Name)
	return ctx
}

func (o tagObserver) End(_ context.Context, op *observe.Op, _ time.Duration, _ error) {
	*o.log = append(*o.log, o.tag+"< "+op.Name)
}

type (
	outerObserveConfig struct{ Log *[]string }
	innerObserveConfig struct{ Log *[]string }
)

// Two modules that observe only the apps that give them a log.
var (
	_ = Register(Module[outerObserveConfig, *[]string]{
		Name:    "observeouter",
		Start:   func(c outerObserveConfig) (*[]string, error) { return c.Log, nil },
		Observe: func(log *[]string) observe.Observer { return observerFor("outer", log) },
	})
	_ = Register(Module[innerObserveConfig, *[]string]{
		Name:    "observeinner",
		Start:   func(c innerObserveConfig) (*[]string, error) { return c.Log, nil },
		Observe: func(log *[]string) observe.Observer { return observerFor("inner", log) },
	})
)

func observerFor(tag string, log *[]string) observe.Observer {
	if log == nil {
		return nil
	}
	return tagObserver{tag, log}
}

func observedPing(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func TestModuleObserve(t *testing.T) {
	serve := func(log *[]string) {
		app, err := New(Options[core.App]{
			Env:    NewEnv(nil),
			Config: Config{Channels: []core.Channel{web.New(web.Config{})}},
			Configure: func(cfg *Config, _ *Env) {
				Section[outerObserveConfig](cfg).Log = log
				Section[innerObserveConfig](cfg).Log = log
			},
			Register: func(a *core.App) { a.HTTP("GET /ping").Command(observedPing) },
		})
		if err != nil {
			t.Fatal(err)
		}
		h, err := web.Handler(app)
		if err != nil {
			t.Fatal(err)
		}
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ping", nil))
	}
	var first, second []string
	serve(&first)
	serve(&second)
	serve(nil) // no observer
	want := []string{
		"outer> GET /ping", "inner> GET /ping",
		"outer> origo.observedPing", "inner> origo.observedPing",
		"inner< origo.observedPing", "outer< origo.observedPing",
		"inner< GET /ping", "outer< GET /ping",
	}
	for _, got := range [][]string{first, second} {
		if !slices.Equal(got, want) {
			t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}

package queue_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/queue"
	"github.com/go-origo/origo/queue/queuetest"
)

type welcome struct {
	UserID int           `json:"user_id" validate:"required,min=1"`
	Wait   time.Duration `json:"wait,omitzero"`
}

type tenant struct {
	Tenant string `json:"tenant" validate:"required"`
}

var welcomeJob = queue.Job[welcome]("emails.welcome")

// testApp is the App of an app that binds jobs.
type testApp struct {
	core.Core[testApp]
	queue.Queue[testApp]
}

func nop(context.Context, welcome) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil }

func options(env map[string]string, routes func(*testApp)) origo.Options[testApp] {
	return origo.Options[testApp]{
		Env:      origo.NewEnv(env),
		Config:   origo.Config{Channels: []core.Channel{queue.New()}},
		Register: routes,
	}
}

func TestBuildErrors(t *testing.T) {
	for want, routes := range map[string]func(*testApp){
		`queue "mail" is not in queue.Config.Queues`: func(a *testApp) { a.QUEUE("x.y", queue.On("mail")).Command(nop) },
		"queue.Attempts must be between":             func(a *testApp) { a.QUEUE("x.y", queue.Attempts(0)).Command(nop) },
		"queue.Priority must be between":             func(a *testApp) { a.QUEUE("x.y", queue.Priority(5)).Command(nop) },
		"queue.Timeout must be positive":             func(a *testApp) { a.QUEUE("x.y", queue.Timeout(0)).Command(nop) },
		"queue x.y is already used at":               func(a *testApp) { a.QUEUE("x.y").Command(nop); a.QUEUE("x.y").Command(nop) },
		`isn't an address such as "emails.welcome"`:  func(a *testApp) { a.QUEUE("x y").Command(nop) },
		"a job name can't start with -":              func(a *testApp) { a.QUEUE("-bad").Command(nop) },
		`requires "tenant", which the command's input does not have`: func(a *testApp) {
			a.Branch().Before(func(ctx context.Context, _ tenant) (context.Context, core.NoErrors) { return ctx, nil }).
				QUEUE("x.y").Command(nop)
		},
		"queue.Backoff can't be negative": func(a *testApp) { a.QUEUE("x.y", queue.Backoff(-1)).Command(nop) },
		"queue.OnFailure takes int": func(a *testApp) {
			a.QUEUE("x.y", queue.OnFailure(func(context.Context, int, error) error { return nil })).Command(nop)
		},
		"a listener of queue.Processed can't be queued": func(a *testApp) {
			a.ONQUEUED(queue.Processed, "x.y").Command(func(context.Context, queue.Result) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
		},
		`use ONQUEUED(event, "x.y")`: func(a *testApp) {
			a.ON(orderPaid).QUEUE("x.y").Command(func(context.Context, paid) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
		},
		"QUEUE is already in this chain": func(a *testApp) {
			a.ONQUEUED(orderPaid, "x.y").QUEUE("x.z").Command(func(context.Context, paid) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
		},
		"the event is nil": func(a *testApp) { a.ONQUEUED(nil, "x.y").Command(nop) },
		"queue can't run a stream command": func(a *testApp) {
			a.QUEUE("x.y").Stream(func(context.Context, core.NoInput, *core.Stream[int]) core.NoErrors { return nil })
		},
	} {
		_, err := origo.New(options(nil, routes))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("New = %v, want %q", err, want)
		}
	}
}

func TestConfigErrors(t *testing.T) {
	for want, env := range map[string]map[string]string{
		`_ "github.com/go-origo/origo/queue/redis"`:  {"QUEUE_DRIVER": "redis"},
		"QUEUE_DRIVER=database needs the default":    {"QUEUE_DRIVER": "database"},
		"QUEUES must list queues with their workers": {"QUEUE_QUEUES": "default"},
		"QUEUES names a queue twice":                 {"QUEUE_QUEUES": "a=1,a=2"},
		"a queue name must be":                       {"QUEUE_QUEUES": "a--b=1"},
		"the workers of a queue must be":             {"QUEUE_QUEUES": "a=-1"},
		"Attempts must be between":                   {"QUEUE_ATTEMPTS": "0"},
		"Timeout must be positive":                   {"QUEUE_TIMEOUT": "0s"},
		"PollInterval must be at least":              {"QUEUE_POLL_INTERVAL": "1ms"},
		"ShutdownTimeout must be positive":           {"QUEUE_SHUTDOWN_TIMEOUT": "0s"},
	} {
		_, err := origo.New(options(env, nil))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("New(%v) = %v, want %q", env, err, want)
		}
	}
}

// call runs f inside a command of the app of o.
func call(t *testing.T, o origo.Options[testApp], f func(context.Context) error) error {
	t.Helper()
	var cmd *core.Command[core.NoInput, core.NoOutput]
	routes := o.Register
	o.Register = func(a *testApp) {
		if routes != nil {
			routes(a)
		}
		cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, f(ctx)
		})
	}
	app, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	_, err = cmd.Call(t.Context(), core.NoInput{})
	return err
}

func TestDispatchChecks(t *testing.T) {
	bind := func(a *testApp) { a.QUEUE("emails.welcome").Command(nop) }
	o, jobs := queuetest.Isolate(options(nil, bind))
	err := call(t, o, func(ctx context.Context) error {
		if err := welcomeJob.Dispatch(ctx, welcome{}); err == nil {
			t.Error("Dispatch accepted an invalid input")
		} else if e, ok := errors.AsType[*core.Error](err); !ok || e.Category != core.CategoryInvalid {
			t.Errorf("invalid input = %v", err)
		}
		if err := queue.Job[welcome]("nope").Dispatch(ctx, welcome{UserID: 1}); err == nil || !strings.Contains(err.Error(), "no command is bound") {
			t.Errorf("unknown job = %v", err)
		}
		if err := queue.Job[int]("emails.welcome").Dispatch(ctx, 1); err == nil || !strings.Contains(err.Error(), "the input is int") {
			t.Errorf("wrong type = %v", err)
		}
		for _, d := range []time.Duration{-time.Hour, 0, time.Millisecond, 48 * time.Hour} {
			if err := welcomeJob.Dispatch(ctx, welcome{UserID: 1}, queue.UniqueFor(d)); err == nil {
				t.Errorf("UniqueFor(%v) accepted", d)
			}
		}
		return welcomeJob.Dispatch(ctx, welcome{UserID: 7})
	})
	if err != nil {
		t.Fatal(err)
	}
	queuetest.AssertCount(t, jobs, 1)
	queuetest.AssertDispatched(t, jobs, welcomeJob, func(in welcome) bool { return in.UserID == 7 })
	queuetest.AssertNotDispatched(t, jobs, welcomeJob, func(in welcome) bool { return in.UserID == 8 })
}

func TestDelayUsesTheAppClock(t *testing.T) {
	now := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	o, jobs := queuetest.Isolate(options(nil, func(a *testApp) { a.QUEUE("emails.welcome").Command(nop) }))
	o.Clock = func() time.Time { return now }
	if err := call(t, o, func(ctx context.Context) error {
		return welcomeJob.Dispatch(ctx, welcome{UserID: 1}, queue.Delay(time.Minute))
	}); err != nil {
		t.Fatal(err)
	}
	if at := jobs.Jobs()[0].At; !at.Equal(now.Add(time.Minute)) {
		t.Errorf("At = %v", at)
	}
}

type reserved struct {
	Key string `json:"$unique"`
}

func TestReservedInputField(t *testing.T) {
	_, err := origo.New(options(nil, func(a *testApp) {
		a.QUEUE("reserved").Command(func(context.Context, reserved) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
	}))
	if err == nil || !strings.Contains(err.Error(), "is reserved by queue.UniqueBy") {
		t.Errorf("New = %v", err)
	}
}

func TestDispatchOptions(t *testing.T) {
	now := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	o, jobs := queuetest.Isolate(options(nil, func(a *testApp) { a.QUEUE("emails.welcome").Command(nop) }))
	o.Clock = func() time.Time { return now }
	if err := call(t, o, func(ctx context.Context) error {
		in, debounce := welcome{UserID: 1}, queue.Debounce("k", time.Hour, time.Minute)
		for name, opts := range map[string][]queue.Option{
			"Delay first": {queue.Delay(time.Second), debounce},
			"Delay last":  {debounce, queue.Delay(time.Second)},
			"At first":    {queue.At(now), debounce},
			"At last":     {debounce, queue.At(now)},
			"empty key":   {queue.UniqueBy("")},
		} {
			if welcomeJob.Dispatch(ctx, in, opts...) == nil {
				t.Errorf("%s: accepted", name)
			}
		}
		return welcomeJob.Dispatch(ctx, in, debounce)
	}); err != nil {
		t.Fatal(err)
	}
	queuetest.AssertCount(t, jobs, 1)
	if at := jobs.Jobs()[0].At; !at.Equal(now.Add(time.Minute)) {
		t.Errorf("the first debounced job runs at %v, not within the limit", at)
	}
}

func TestChannelServesOneApp(t *testing.T) {
	o := options(nil, func(a *testApp) { a.QUEUE("emails.welcome").Command(nop) })
	if _, err := origo.New(o); err != nil {
		t.Fatal(err)
	}
	if _, err := origo.New(o); err == nil || !strings.Contains(err.Error(), "already attached") {
		t.Errorf("second app = %v", err)
	}
}

func TestCommands(t *testing.T) {
	var out bytes.Buffer
	app, err := origo.New(origo.Options[testApp]{Env: origo.NewEnv(nil), Config: origo.Config{
		Channels: []core.Channel{cli.New(cli.Config{Out: &out}), queue.New()},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Exec(t.Context(), "queue:work"); err == nil || !strings.Contains(err.Error(), "nothing to work") {
		t.Errorf("queue:work without jobs = %v", err)
	}
}

func TestConfigureReplacesABadVariable(t *testing.T) {
	o := options(map[string]string{"QUEUE_QUEUES": "default"}, nil)
	o.Configure = func(cfg *origo.Config, _ *origo.Env) {
		origo.Section[queue.Config](cfg).Queues = map[string]int{"default": 1}
	}
	if _, err := origo.New(o); err != nil {
		t.Error(err)
	}
}

func TestDispatchWithoutChannel(t *testing.T) {
	dispatch := func(ctx context.Context) error { return welcomeJob.Dispatch(ctx, welcome{UserID: 1}) }
	o := options(nil, nil)
	o.Channels = nil
	if err := call(t, o, dispatch); err == nil || !strings.Contains(err.Error(), "no queue channel") {
		t.Errorf("without a channel = %v", err)
	}
}

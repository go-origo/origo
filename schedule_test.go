package origo

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/runlock"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

type purgeJob struct {
	log  *lifeLog
	fail bool
}

type purgeFailed struct{ core.Unavailable[purgeFailed] }

func (purgeFailed) Error() string { return "database down" }

func (p *purgeJob) Purge(context.Context, core.NoInput) (core.NoOutput, core.Err[purgeFailed]) {
	p.log.add("purge")
	if p.fail {
		return core.NoOutput{}, purgeFailed{}
	}
	return core.NoOutput{}, nil
}

func (p *purgeJob) Report(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func scheduleOptions(log *lifeLog, job *purgeJob) Options[core.App] {
	o := lifeOptions(log, nil)
	berlin, _ := time.LoadLocation("Europe/Berlin")
	o.Config = Config{Channels: []core.Channel{web.New(web.Config{}), cron.New(cron.Config{Location: time.UTC})}}
	o.Register = func(a *core.App) {
		a.HTTP("POST /purge").CRON("@every 1h").Command(job.Purge)
		a.CRON("0 3 * * *", cron.Location(berlin)).Command(job.Report)
		a.HTTP("GET /x").Command(greet)
	}
	return o
}

func TestBuiltinSchedule(t *testing.T) {
	scheduleNow = func() time.Time { return time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { scheduleNow = time.Now })

	log := &lifeLog{}
	_, code, out, errOut := runBuiltin(t, scheduleOptions(log, &purgeJob{log: log}), "schedule:list")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{
		"purgeJob.Purge", "@every 1h", "every 1h0m0s from start",
		"purgeJob.Report", "0 3 * * *", "2026-12-16 03:00 CET",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("schedule:list misses %q:\n%s", want, out)
		}
	}
	if got := log.get(); slices.Contains(got, "purge") || len(got) != 4 {
		t.Errorf("schedule:list calls = %v, want the modules started and stopped, no job", got)
	}

	_, code, out, _ = runBuiltin(t, scheduleOptions(&lifeLog{}, &purgeJob{log: &lifeLog{}}), "schedule:list", "--json")
	if code != 0 || !strings.Contains(out, `"every":"1h0m0s"`) || !strings.Contains(out, `"next":"2026-12-16T03:00:00+01:00"`) {
		t.Fatalf("schedule:list --json = %d %s", code, out)
	}

	_, code, out, _ = runBuiltin(t, Options[core.App]{Env: NewEnv(nil), Config: Config{Channels: []core.Channel{web.New(web.Config{})}}, Register: func(a *core.App) {
		a.HTTP("GET /x").Command(greet)
	}}, "schedule:list")
	if code != 0 || out != "no scheduled jobs\n" {
		t.Fatalf("schedule:list without cron = %d %q", code, out)
	}
}

func TestBuiltinScheduleRun(t *testing.T) {
	log := &lifeLog{}
	_, code, out, errOut := runBuiltin(t, scheduleOptions(log, &purgeJob{log: log}), "schedule:run", "purgeJob.Purge")
	if code != 0 || !strings.Contains(out, "Purge: done in") {
		t.Fatalf("schedule:run = %d\nstdout: %s\nstderr: %s", code, out, errOut)
	}
	want := []string{"start lifea", "start lifeb", "purge", "stop lifeb", "stop lifea"}
	if got := log.get(); !slices.Equal(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}

	// The job's failure is the exit status.
	log = &lifeLog{}
	_, code, _, errOut = runBuiltin(t, scheduleOptions(log, &purgeJob{log: log, fail: true}), "schedule:run", "POST /purge")
	if wantCode := core.ExitCode(purgeFailed{}); code != wantCode || !strings.Contains(errOut, "database down") {
		t.Fatalf("failed job: exit %d (want %d): %s", code, wantCode, errOut)
	}

	for _, tc := range []struct {
		args []string
		code int
		msg  string
	}{
		{[]string{"schedule:run", "Nope"}, core.ExitCode(core.ChannelError(channel.Key{}, core.CategoryNotFound, "", "")), "no scheduled job matches"},
		{[]string{"schedule:run", "GET /x"}, core.ExitCode(core.ChannelError(channel.Key{}, core.CategoryNotFound, "", "")), "no scheduled job matches"},
		{[]string{"schedule:run"}, 2, "takes one job"},
	} {
		log := &lifeLog{}
		_, code, _, errOut := runBuiltin(t, scheduleOptions(log, &purgeJob{log: log}), tc.args...)
		if code != tc.code || !strings.Contains(errOut, tc.msg) || slices.Contains(log.get(), "purge") {
			t.Errorf("%v: exit %d (want %d), log %v: %s", tc.args, code, tc.code, log.get(), errOut)
		}
	}
}

func TestBuiltinEventList(t *testing.T) {
	created := core.Event[greetIn]("todo.created")
	moved := core.KeyedEvent[greetIn]("todo.moved")
	o := Options[core.App]{
		Env:    NewEnv(nil),
		Config: Config{Channels: []core.Channel{web.New(web.Config{}), ws.New(ws.Config{})}, Broker: core.NewMemoryBroker()},
		Register: func(a *core.App) {
			a.ON(created).Command(func(context.Context, greetIn) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
			a.HTTP("GET /x").Command(greet)
			a.WS("todo.moved").Subscribe(moved, func(context.Context, core.NoInput) (string, core.NoErrors) { return "7", nil })
		},
	}
	_, code, out, errOut := runBuiltin(t, o, "event:list")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "EVENT") ||
		!strings.Contains(lines[1], "todo.created") || !strings.Contains(lines[1], "no") || !strings.Contains(lines[1], "schedule_test.go:") ||
		!strings.Contains(lines[2], "todo.moved") || !strings.Contains(lines[2], "yes") || !strings.HasSuffix(lines[2], "-") {
		t.Fatalf("event:list:\n%s", out)
	}
	_, code, out, _ = runBuiltin(t, o, "event:list", "--json")
	if code != 0 || !strings.Contains(out, `"name":"todo.moved"`) || !strings.Contains(out, `"keyed":true`) {
		t.Fatalf("event:list --json = %d %s", code, out)
	}
	// A keyed event only listened to, and one only broadcast, keep their declaration.
	archived := core.KeyedEvent[greetIn]("todo.archived")
	pinged := core.Event[greetIn]("todo.pinged")
	_, code, out, _ = runBuiltin(t, Options[core.App]{
		Env:    NewEnv(nil),
		Config: Config{Channels: []core.Channel{web.New(web.Config{})}, Broker: core.NewMemoryBroker(), Broadcast: []core.EventSpec{pinged}},
		Register: func(a *core.App) {
			a.ON(archived).Command(func(context.Context, greetIn) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
		},
	}, "event:list", "--json")
	if code != 0 || !strings.Contains(out, `{"name":"todo.archived","keyed":true,"payload":`) || !strings.Contains(out, `{"name":"todo.pinged","broadcast":true,"payload":`) {
		t.Fatalf("declarations = %d %s", code, out)
	}
	_, _, out, _ = runBuiltin(t, Options[core.App]{Env: NewEnv(nil), Config: Config{Channels: []core.Channel{web.New(web.Config{})}}, Register: func(a *core.App) {
		a.HTTP("GET /x").Command(greet)
	}}, "event:list")
	if out != "no events\n" {
		t.Fatalf("event:list without events = %q", out)
	}
}

func TestBuiltinScheduleUsesAppClock(t *testing.T) {
	o := scheduleOptions(&lifeLog{}, &purgeJob{log: &lifeLog{}})
	o.Clock = func() time.Time { return time.Date(2030, 6, 1, 12, 0, 0, 0, time.UTC) }
	_, code, out, errOut := runBuiltin(t, o, "schedule:list", "--json")
	if code != 0 || !strings.Contains(out, `"next":"2030-06-02T03:00:00+02:00"`) {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
}

// lockCache stands for origo/cache, on a store that is shared or not.
func lockCache(t *testing.T, shared bool) {
	runlock.Lock = func(context.Context, string, time.Duration) (*runlock.Held, error) {
		return &runlock.Held{
			Refresh: func(context.Context, time.Duration) error { return nil },
			Release: func(context.Context) error { return nil },
		}, nil
	}
	runlock.Shared = func(context.Context) bool { return shared }
	runlock.IsHeld = func(context.Context, string) (bool, error) { return false, nil }
	t.Cleanup(func() { runlock.Lock, runlock.Shared, runlock.IsHeld, runlock.Clear = nil, nil, nil, nil })
}

func TestScheduleListLocks(t *testing.T) {
	scheduleNow = func() time.Time { return time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { scheduleNow = time.Now })
	o := scheduleOptions(&lifeLog{}, &purgeJob{log: &lifeLog{}})
	o.Register = func(a *core.App) {
		job := &purgeJob{}
		a.CRON("0 3 * * *", cron.OnOneRunner()).Command(job.Report)
		a.CRON("@every 5m", cron.OnOneRunner(), cron.WithoutOverlapping()).Command(job.Purge)
	}
	for _, shared := range []bool{true, false} {
		lockCache(t, shared)
		_, code, out, errOut := runBuiltin(t, o, "schedule:list")
		want := "JOB                    SCHEDULE   OPTIONS                          NEXT\n" +
			"origo.purgeJob.Report  0 3 * * *  one runner                       2026-12-16 03:00 UTC\n" +
			"origo.purgeJob.Purge   @every 5m  one runner, without overlapping  every 5m0s from start\n"
		if code != 0 || out != want {
			t.Fatalf("schedule:list = %d\n%s\nwant\n%s", code, out, want)
		}
		if warned := strings.Contains(errOut, "warning: the memory cache"); warned == shared {
			t.Fatalf("shared %v: stderr = %q", shared, errOut)
		}
	}
	_, _, out, _ := runBuiltin(t, o, "schedule:list", "--json")
	if !strings.Contains(out, `"onOneRunner":true,"withoutOverlapping":true}`) || strings.Contains(out, "warning") {
		t.Fatalf("schedule:list --json = %s", out)
	}
}

func TestScheduleClearCache(t *testing.T) {
	scheduleNow = func() time.Time { return time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { scheduleNow = time.Now })
	lockCache(t, true)
	held := true // the lock of Report, the first job
	var down error
	runlock.IsHeld = func(_ context.Context, key string) (bool, error) {
		return held && strings.Contains(key, "Report"), down
	}
	runlock.Clear = func(ctx context.Context, key string) (bool, error) {
		if ok, _ := runlock.IsHeld(ctx, key); ok {
			held = false
			return true, nil
		}
		return false, down
	}
	o := scheduleOptions(&lifeLog{}, &purgeJob{log: &lifeLog{}})
	o.Register = func(a *core.App) {
		job := &purgeJob{}
		a.CRON("0 3 * * *", cron.WithoutOverlapping()).Command(job.Report)
		a.CRON("@every 5m", cron.WithoutOverlapping()).Command(job.Purge)
	}
	_, code, out, errOut := runBuiltin(t, o, "schedule:list")
	want := "JOB                             SCHEDULE   OPTIONS              NEXT\n" +
		"origo.purgeJob.Report [locked]  0 3 * * *  without overlapping  2026-12-16 03:00 UTC\n" +
		"origo.purgeJob.Purge            @every 5m  without overlapping  every 5m0s from start\n"
	if code != 0 || out != want {
		t.Fatalf("schedule:list = %d %s\n%s\nwant\n%s", code, errOut, out, want)
	}
	if _, _, out, _ := runBuiltin(t, o, "schedule:list", "--json"); strings.Count(out, `"withoutOverlapping":true,"locked":true}`) != 1 || strings.Count(out, "locked") != 1 {
		t.Fatalf("schedule:list --json = %s", out)
	}
	down = errors.New("cache down") // on the second job: what was cleared is still printed
	if _, code, out, errOut := runBuiltin(t, o, "schedule:clear-cache"); code != 1 || out != "Overlap lock cleared for `origo.purgeJob.Report`.\n" || !strings.Contains(errOut, "cache down") {
		t.Fatalf("schedule:clear-cache = %d %q %q", code, out, errOut)
	}
	if _, code, out, errOut := runBuiltin(t, o, "schedule:list"); code != 0 || !strings.Contains(out, "purgeJob.Purge") || !strings.Contains(errOut, "warning: cannot tell which jobs are locked") || !strings.Contains(errOut, "cache down") {
		t.Fatalf("schedule:list = %d %q %q", code, out, errOut)
	}
	down = nil
	noCron := Options[core.App]{Env: NewEnv(nil), Config: Config{Channels: []core.Channel{web.New(web.Config{})}}, Register: func(a *core.App) { a.HTTP("GET /x").Command(greet) }}
	for _, o := range []Options[core.App]{o, noCron} {
		if _, code, out, errOut := runBuiltin(t, o, "schedule:clear-cache"); code != 0 || out != "No overlap locks found.\n" {
			t.Fatalf("schedule:clear-cache = %d %q %q", code, out, errOut)
		}
	}
	held = true
	for _, tc := range []struct {
		args     []string
		code     int
		out, err string
	}{
		{[]string{"purgeJob.Purge"}, 0, "No overlap locks found.\n", ""},
		{[]string{"purgeJob.Missing"}, 5, "", "no scheduled job matches"},
		{[]string{"purgeJob.Purge", "purgeJob.Report"}, 2, "", "at most one job"},
		{[]string{"purgeJob.Report"}, 0, "Overlap lock cleared for `origo.purgeJob.Report`.\n", ""},
	} {
		if _, code, out, errOut := runBuiltin(t, o, append([]string{"schedule:clear-cache"}, tc.args...)...); code != tc.code || out != tc.out || !strings.Contains(errOut, tc.err) {
			t.Errorf("schedule:clear-cache %v = %d %q %q", tc.args, code, out, errOut)
		}
	}
	runlock.Shared = func(context.Context) bool { return false }
	if _, code, out, errOut := runBuiltin(t, o, "schedule:clear-cache"); code != 1 || out != "" || !strings.Contains(errOut, "memory cache") {
		t.Errorf("schedule:clear-cache on the memory cache = %d %q %q", code, out, errOut)
	}
}

// The jobs are known only once the app is built, and deploy:check never starts a
// module: it may read production's variables on a machine that is not production.
func TestDeployCheckIgnoresLocks(t *testing.T) {
	lockCache(t, false)
	log := &lifeLog{}
	o := scheduleOptions(log, nil)
	o.Register = func(a *core.App) { a.CRON("@daily", cron.OnOneRunner()).Command((&purgeJob{}).Report) }
	_, code, out, errOut := runBuiltin(t, o, "deploy:check")
	if code != 0 || len(log.get()) != 0 {
		t.Fatalf("deploy:check = %d, calls = %v, want no module started\n%s%s", code, log.get(), out, errOut)
	}
}

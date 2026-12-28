package cache_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
)

// jobs are the scheduled commands of the app below, recording when they run.
type jobs struct {
	mu     sync.Mutex
	ran    map[string][]time.Time
	during func(ctx context.Context) // runs inside Sync
}

func (j *jobs) record(name string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.ran == nil {
		j.ran = map[string][]time.Time{}
	}
	j.ran[name] = append(j.ran[name], time.Now())
}

func (j *jobs) Daily(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	j.record("daily")
	return core.NoOutput{}, nil
}

func (j *jobs) Sync(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
	j.record("sync")
	if j.during != nil {
		j.during(ctx)
	}
	return core.NoOutput{}, nil
}

// scheduled is an app with a report that one copy sends and a feed that one copy
// syncs at a time, as an application writes it.
func scheduled(j *jobs, store cache.Store) origo.Options[core.App] {
	return origo.Options[core.App]{
		Env:    origo.NewEnv(map[string]string{"APP_ENV": "production"}),
		Config: origo.Config{Cron: &cron.Config{}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[cache.Config](cfg).Store = store
		},
		Routes: func(a *core.App) {
			a.Cron("0 3 * * *", cron.OnOneRunner()).Command(j.Daily)
			a.Cron("@every 5m", cron.OnOneRunner(), cron.WithoutOverlapping()).Command(j.Sync)
		},
	}
}

// shared hides that the store is the memory driver's: to origo it is one that
// several processes reach.
type shared struct{ cache.Store }

func TestCronJobsRunOnOneCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j, store := &jobs{}, shared{cache.NewMemory(time.Now)}
		ctx, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		for range 3 {
			app, err := origo.New(scheduled(j, store))
			if err != nil {
				t.Fatal(err)
			}
			wg.Go(func() {
				if err := app.Exec(ctx); err != nil {
					t.Error(err)
				}
			})
			time.Sleep(time.Minute)
		}
		time.Sleep(4 * time.Hour)
		cancel()
		wg.Wait()
		if got := j.ran["daily"]; len(got) != 1 || !got[0].Equal(time.Date(2000, 1, 1, 3, 0, 0, 0, time.UTC)) {
			t.Errorf("daily ran at %v, want 03:00 once", got)
		}
		intervals := map[time.Time]bool{}
		for _, at := range j.ran["sync"] {
			intervals[at.Truncate(5*time.Minute)] = true
		}
		if len(intervals) != 48 || len(j.ran["sync"]) != 48 {
			t.Errorf("sync ran %d times in %d intervals, want 48", len(j.ran["sync"]), len(intervals))
		}
	})
}

func TestCronOverlapLock(t *testing.T) {
	j, c := &jobs{}, newClock()
	store := shared{cache.NewMemory(c.Now)}
	first, err := origo.New(scheduled(j, store))
	if err != nil {
		t.Fatal(err)
	}
	second, err := origo.New(scheduled(j, store))
	if err != nil {
		t.Fatal(err)
	}
	syncOn := func(app *core.App) error { return cron.Trigger(t.Context(), app, app.Commands()[1]) }
	j.during = func(ctx context.Context) {
		j.during = nil
		if err := syncOn(second); !errors.Is(err, cron.ErrJobRunning) {
			t.Errorf("Trigger on another copy = %v, want ErrJobRunning", err)
		}
		c.travel(25 * time.Hour) // the lock ends, as if the first copy had died
		if err := syncOn(second); err != nil {
			t.Errorf("Trigger after 24 hours = %v", err)
		}
	}
	if err := syncOn(first); err != nil {
		t.Fatalf("a run that outlasts its lock = %v, want a warning only", err)
	}
	if n := len(j.ran["sync"]); n != 2 {
		t.Fatalf("%d runs, want 2", n)
	}
}

// A copy killed during a run leaves its lock, which schedule:clear-cache releases from
// a process of its own.
func TestScheduleClearCache(t *testing.T) {
	store := shared{cache.NewMemory(time.Now)}
	builtin := func(name string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if _, code := origo.Builtin(scheduled(&jobs{}, store), []string{name}, &out, &errOut); code != 0 {
			t.Fatalf("%s = %d: %s", name, code, errOut.String())
		}
		return out.String()
	}
	other, err := origo.New(scheduled(&jobs{}, store))
	if err != nil {
		t.Fatal(err)
	}
	killed, err := origo.New(scheduled(&jobs{during: func(ctx context.Context) {
		if out := builtin("schedule:list"); strings.Count(out, "[locked]") != 1 || !strings.Contains(out, "jobs.Sync [locked]") {
			t.Errorf("schedule:list during a run:\n%s", out)
		}
		if out := builtin("schedule:clear-cache"); !strings.HasPrefix(out, "Overlap lock cleared for `") || !strings.HasSuffix(out, "jobs.Sync`.\n") {
			t.Errorf("schedule:clear-cache printed %q", out)
		}
		if err := cron.Trigger(ctx, other, other.Commands()[1]); err != nil {
			t.Errorf("Trigger after schedule:clear-cache = %v", err)
		}
	}}, store))
	if err != nil {
		t.Fatal(err)
	}
	if err := cron.Trigger(t.Context(), killed, killed.Commands()[1]); err != nil {
		t.Fatal(err)
	}
	if out := builtin("schedule:clear-cache"); out != "No overlap locks found.\n" {
		t.Errorf("schedule:clear-cache without locks printed %q", out)
	}
	if out := builtin("schedule:list"); strings.Contains(out, "[locked]") {
		t.Errorf("schedule:list without locks:\n%s", out)
	}
}

// With the failover driver the locks are in the first store, under its prefix, also while
// that store is resting.
func TestScheduleLocksOnFailover(t *testing.T) {
	logs(t)
	first := newFlaky()
	o := scheduled(&jobs{}, nil)
	o.Env = origo.NewEnv(map[string]string{"APP_ENV": "production", "CACHE_PREFIX": "blog:"})
	o.Configure = func(cfg *origo.Config, _ *origo.Env) {
		chain(shared{first}, shared{newFlaky()})(origo.Section[cache.Config](cfg))
	}
	app, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	other, err := origo.New(scheduledOn(o, func(ctx context.Context) {
		first.down.Store(true)
		_ = cache.Put(ctx, "k", 1, time.Hour) // the failover moves on
		if locked, err := cron.Locked(ctx, app); !errors.Is(err, errRefused) {
			t.Errorf("Locked while the first store is down = %v, %v, want its error", locked, err)
		}
		if cleared, err := cron.ClearLocks(ctx, app); !errors.Is(err, errRefused) {
			t.Errorf("ClearLocks while the first store is down = %v, %v, want its error", cleared, err)
		}
		first.down.Store(false)
		if locked, err := cron.Locked(ctx, app); len(locked) != 1 || err != nil {
			t.Errorf("Locked = %v, %v, want the job", locked, err)
		}
		if cleared, err := cron.ClearLocks(ctx, app); len(cleared) != 1 || err != nil {
			t.Errorf("ClearLocks = %v, %v, want the job", cleared, err)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := cron.Trigger(t.Context(), other, other.Commands()[1]); err != nil {
		t.Fatal(err)
	}
	if locked, err := cron.Locked(t.Context(), app); len(locked) != 0 || err != nil {
		t.Errorf("Locked after ClearLocks = %v, %v", locked, err)
	}
}

// scheduledOn is o with a Sync that calls during.
func scheduledOn(o origo.Options[core.App], during func(context.Context)) origo.Options[core.App] {
	o.Routes = scheduled(&jobs{during: during}, nil).Routes
	return o
}

// hanging never answers a release: it waits for its ctx.
type hanging struct{ cache.Store }

func (hanging) ForgetIf(ctx context.Context, _ string, _ []byte) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

// late carries its nth lock call out only after the caller gave up, as PostgreSQL
// does with a statement that waited for a table lock.
type late struct {
	cache.Store
	nth, calls int
}

func (s *late) CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	s.calls++
	if s.calls != s.nth {
		return s.Store.CompareAndSwap(ctx, key, old, value, ttl)
	}
	<-ctx.Done()
	_, _ = s.Store.CompareAndSwap(context.WithoutCancel(ctx), key, old, value, ttl)
	return false, ctx.Err()
}

func TestCronLockTakenAfterTheTimeoutEnds(t *testing.T) {
	for nth := 1; nth <= 2; nth++ {
		synctest.Test(t, func(t *testing.T) {
			j := &jobs{}
			app, err := origo.New(scheduled(j, &late{Store: cache.NewMemory(time.Now), nth: nth}))
			if err != nil {
				t.Fatal(err)
			}
			syncNow := func() error { return cron.Trigger(t.Context(), app, app.Commands()[1]) }
			if err := syncNow(); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Trigger = %v, want a deadline", err)
			}
			time.Sleep(10 * time.Second)
			if err := syncNow(); err != nil || len(j.ran["sync"]) != 1 {
				t.Errorf("call %d was late: Trigger = %v after %d runs, want the job to run again", nth, err, len(j.ran["sync"]))
			}
		})
	}
}

func TestCronReleaseEndsWithItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, err := origo.New(scheduled(&jobs{}, hanging{cache.NewMemory(time.Now)}))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		err = cron.Trigger(t.Context(), app, app.Commands()[1])
		if took := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || took > time.Minute {
			t.Fatalf("Trigger = %v after %s, want a deadline", err, took)
		}
	})
}

// The documented setup without CACHE_DRIVER: deploy:check sees it in the configuration.
func TestDeployCheckCronOnMemory(t *testing.T) {
	for driver, want := range map[string]bool{cache.Memory: true, "other": false} {
		o := scheduled(&jobs{}, nil)
		o.Env = origo.NewEnv(map[string]string{"APP_ENV": "production", "CACHE_DRIVER": driver, "CACHE_URL": "other://"})
		o.Configure = func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[cache.Config](cfg).Drivers = []cache.Driver{{Name: "other", Open: func(string) (cache.Store, error) {
				t.Error("deploy:check opened the store")
				return nil, errors.New("opened")
			}}}
		}
		var out, errOut bytes.Buffer
		if _, code := origo.Builtin(o, []string{"deploy:check"}, &out, &errOut); code != 0 {
			t.Fatalf("deploy:check = %d: %s", code, errOut.String())
		}
		if warned := strings.Contains(out.String(), "cron.OnOneRunner"); warned != want {
			t.Errorf("CACHE_DRIVER=%s:\n%s", driver, out.String())
		}
	}
}

func TestScheduleListWarnsAboutMemory(t *testing.T) {
	for name, store := range map[string]cache.Store{"memory": nil, "shared": shared{cache.NewMemory(time.Now)}} {
		t.Run(name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if _, code := origo.Builtin(scheduled(&jobs{}, store), []string{"schedule:list"}, &out, &errOut); code != 0 {
				t.Fatalf("schedule:list = %d: %s", code, errOut.String())
			}
			lines := slices.Collect(strings.Lines(out.String()))
			if len(lines) != 3 || !strings.Contains(lines[1], "one runner ") || !strings.Contains(lines[2], "one runner, without overlapping") {
				t.Errorf("schedule:list:\n%s", out.String())
			}
			if warned := strings.Contains(errOut.String(), "memory cache"); warned != (store == nil) {
				t.Errorf("schedule:list warns: %q", errOut.String())
			}
		})
	}
}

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

func TestCronWarnsAboutMemory(t *testing.T) {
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
			out.Reset()
			if _, code := origo.Builtin(scheduled(&jobs{}, store), []string{"deploy:check"}, &out, &errOut); code != 0 {
				t.Fatalf("deploy:check = %d: %s", code, errOut.String())
			}
			if warned := strings.Contains(out.String(), "warning deploy-cron: cron.OnOneRunner"); warned != (store == nil) {
				t.Errorf("deploy:check:\n%s", out.String())
			}
		})
	}
}

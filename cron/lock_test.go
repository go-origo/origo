package cron_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/runlock"
)

// lockStore is a cache that every app of a test shares.
type lockStore struct {
	mu      sync.Mutex
	expires map[string]time.Time
	owner   map[string]int
	owners  int
	taken   []string
	err     error // of Lock
	lostErr error // of release

	lockDelay, releaseDelay, heldDelay time.Duration // how long the store takes to answer
}

// answer waits for d as a slow store does: until ctx ends.
func answer(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
	return ctx.Err()
}

// useLocks installs a shared store in place of origo/cache.
func useLocks(t *testing.T) *lockStore {
	s := &lockStore{expires: map[string]time.Time{}, owner: map[string]int{}}
	runlock.Lock, runlock.IsHeld, runlock.Clear = s.lock, s.isHeld, s.clear
	t.Cleanup(func() { runlock.Lock, runlock.IsHeld, runlock.Clear = nil, nil, nil })
	return s
}

func (s *lockStore) lock(ctx context.Context, key string, ttl time.Duration) (*runlock.Held, error) {
	if err := answer(ctx, s.lockDelay); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	if time.Now().Before(s.expires[key]) {
		return nil, nil
	}
	s.owners++
	owner := s.owners
	s.expires[key], s.owner[key] = time.Now().Add(ttl), owner
	s.taken = append(s.taken, key)
	own := func() error {
		switch {
		case s.lostErr != nil:
			return s.lostErr
		case s.owner[key] != owner || !time.Now().Before(s.expires[key]):
			return runlock.ErrLost
		}
		return nil
	}
	return &runlock.Held{
		Refresh: func(_ context.Context, ttl time.Duration) error {
			s.mu.Lock()
			defer s.mu.Unlock()
			err := own()
			if err == nil {
				s.expires[key] = time.Now().Add(ttl)
			}
			return err
		},
		Release: func(ctx context.Context) error {
			if err := answer(ctx, s.releaseDelay); err != nil {
				return err
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			err := own()
			if err == nil {
				delete(s.expires, key)
			}
			return err
		},
	}, nil
}

func (s *lockStore) isHeld(ctx context.Context, key string) (bool, error) {
	if err := answer(ctx, s.heldDelay); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Now().Before(s.expires[key]), s.err
}

func (s *lockStore) clear(ctx context.Context, key string) (bool, error) {
	held, err := s.isHeld(ctx, key)
	if held {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.expires, key)
	}
	return held, err
}

// fail makes every later call of the store fail with err, or work again with nil.
func (s *lockStore) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err, s.lostErr = err, err
}

// held returns the locks nobody released, expired ones included, and when they end.
func (s *lockStore) held() map[string]time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.expires)
}

// runs records when a job ran, over all apps.
type runs struct {
	mu    sync.Mutex
	at    []time.Time
	takes time.Duration
	then  func()
}

func (r *runs) Job(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	r.mu.Lock()
	r.at = append(r.at, time.Now())
	r.mu.Unlock()
	time.Sleep(r.takes)
	if r.then != nil {
		r.then()
	}
	return core.NoOutput{}, nil
}

func (r *runs) times() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.at)
}

// serve starts one copy of the app and returns how to stop it.
func serve(t *testing.T, cfg cron.Config, routes func(*core.App)) (stop func()) {
	t.Helper()
	app := boot.New(core.App{}, cron.New(cfg))
	routes(app)
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Exec(ctx) }()
	return func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Exec = %v", err)
		}
	}
}

func TestOnOneRunner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks, r := useLocks(t), &runs{}
		routes := func(a *core.App) { a.CRON("0 3 * * *", cron.OnOneRunner()).Command(r.Job) }
		for range 3 {
			defer serve(t, cron.Config{}, routes)()
		}
		time.Sleep(28 * time.Hour)
		synctest.Wait()
		want := []time.Time{time.Date(2000, 1, 1, 3, 0, 0, 0, time.UTC), time.Date(2000, 1, 2, 3, 0, 0, 0, time.UTC)}
		if got := r.times(); !slices.EqualFunc(got, want, time.Time.Equal) {
			t.Fatalf("runs = %v, want %v", got, want)
		}
		// Each lock stays for an hour, so a copy with a slow clock finds it.
		ends := slices.SortedFunc(maps.Values(locks.held()), time.Time.Compare)
		if len(ends) != 2 || !ends[1].Equal(want[1].Add(time.Hour)) {
			t.Fatalf("the locks end at %v", ends)
		}
	})
}

// The copies start at different moments, so their intervals do not line up.
func TestOnOneRunnerEvery(t *testing.T) {
	for _, every := range []time.Duration{5 * time.Minute, 6 * time.Hour} {
		t.Run(every.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				useLocks(t)
				r := &runs{}
				routes := func(a *core.App) { a.CRON("@every "+every.String(), cron.OnOneRunner()).Command(r.Job) }
				defer serve(t, cron.Config{}, routes)()
				time.Sleep(every / 4)
				defer serve(t, cron.Config{}, routes)()
				time.Sleep(every / 2)
				defer serve(t, cron.Config{}, routes)()
				time.Sleep(10 * every)
				synctest.Wait()
				seen := map[time.Time]int{}
				for _, at := range r.times() {
					seen[at.Truncate(every)]++
				}
				if len(seen) != 10 || len(r.times()) != 10 {
					t.Fatalf("runs = %v, want one in each of 10 intervals", r.times())
				}
			})
		})
	}
}

// The repeated hour of the end of daylight saving time is two scheduled times.
func TestOnOneRunnerDaylightSaving(t *testing.T) {
	rome, err := time.LoadLocation("Europe/Rome")
	if err != nil {
		t.Skip(err)
	}
	for _, day := range []time.Time{time.Date(2000, 3, 26, 0, 0, 0, 0, rome), time.Date(2000, 10, 29, 0, 0, 0, 0, rome)} {
		synctest.Test(t, func(t *testing.T) {
			useLocks(t)
			r := &runs{}
			routes := func(a *core.App) {
				a.CRON("30 * * * *", cron.OnOneRunner(), cron.Location(rome)).Command(r.Job)
			}
			time.Sleep(time.Until(day))
			for range 2 {
				defer serve(t, cron.Config{}, routes)()
			}
			end := day.AddDate(0, 0, 1)
			time.Sleep(time.Until(end))
			synctest.Wait()
			if got, want := len(r.times()), int(end.Sub(day).Hours()); got != want || want == 24 {
				t.Fatalf("%s: %d runs, want %d", day.Format(time.DateOnly), got, want)
			}
		})
	}
}

func TestLockErrorSkipsTheRun(t *testing.T) {
	for name, opt := range map[string]core.CronOption{"one runner": cron.OnOneRunner(), "overlap": cron.WithoutOverlapping()} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				locks, r := useLocks(t), &runs{}
				down := errors.New("cache down")
				locks.err = down
				var errs []error
				defer serve(t, cron.Config{OnError: func(_ *core.Info, err error) { errs = append(errs, err) }}, func(a *core.App) {
					a.CRON("@hourly", opt).Command(r.Job)
				})()
				time.Sleep(90 * time.Minute)
				synctest.Wait()
				if len(r.times()) != 0 || len(errs) != 1 || !errors.Is(errs[0], down) {
					t.Fatalf("runs = %v, errors = %v: want no run and one error", r.times(), errs)
				}
			})
		})
	}
}

func TestWithoutOverlapping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		useLocks(t)
		// Each run outlasts the next tick, so every second one is skipped, on both copies.
		r := &runs{takes: 90 * time.Minute}
		routes := func(a *core.App) { a.CRON("@hourly", cron.WithoutOverlapping()).Command(r.Job) }
		for range 2 {
			defer serve(t, cron.Config{Overlap: true}, routes)()
		}
		time.Sleep(4*time.Hour + time.Minute)
		synctest.Wait()
		if got := r.times(); len(got) != 2 || got[1].Sub(got[0]) != 2*time.Hour {
			t.Fatalf("runs = %v, want 01:00 and 03:00", got)
		}
	})
}

// A skipped run must not use up the scheduled time of the OnOneRunner lock.
func TestOverlapLockComesFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks, r := useLocks(t), &runs{takes: 90 * time.Minute}
		for range 2 {
			defer serve(t, cron.Config{}, func(a *core.App) {
				a.CRON("@hourly", cron.OnOneRunner(), cron.WithoutOverlapping()).Command(r.Job)
			})()
		}
		time.Sleep(2*time.Hour + time.Minute)
		synctest.Wait()
		if len(r.times()) != 1 || len(locks.held()) != 2 {
			t.Fatalf("runs = %v, locks = %v: want one run with its two locks", r.times(), locks.held())
		}
	})
}

// A copy that loses the scheduled time to a finished run gives the overlap lock back.
func TestLostElectionReleasesOverlapLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks, r := useLocks(t), &runs{}
		for range 2 {
			defer serve(t, cron.Config{}, func(a *core.App) {
				a.CRON("@every 1h", cron.OnOneRunner(), cron.WithoutOverlapping()).Command(r.Job)
			})()
			time.Sleep(time.Minute)
		}
		time.Sleep(3 * time.Hour)
		synctest.Wait()
		for key := range locks.held() {
			if strings.HasSuffix(key, ":overlap") {
				t.Errorf("%s is still held", key)
			}
		}
		if len(r.times()) != 3 {
			t.Fatalf("runs = %v, want 3", r.times())
		}
	})
}

func TestOverlapLockReleased(t *testing.T) {
	for name, tc := range map[string]struct {
		then  func()
		takes time.Duration
	}{
		"after a panic":    {then: func() { panic("boom") }},
		"after a shutdown": {takes: time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				locks, r := useLocks(t), &runs{takes: tc.takes, then: tc.then}
				stop := serve(t, cron.Config{OnError: func(*core.Info, error) {}}, func(a *core.App) {
					a.CRON("@hourly", cron.WithoutOverlapping()).Command(r.Job)
				})
				time.Sleep(time.Hour + time.Minute)
				synctest.Wait()
				if tc.takes > 0 && len(locks.held()) != 1 {
					t.Fatalf("locks during the run = %v", locks.held())
				}
				stop()
				if len(r.times()) != 1 || len(locks.held()) != 0 {
					t.Fatalf("runs = %v, locks = %v: want one run and no lock", r.times(), locks.held())
				}
			})
		})
	}
}

// The app stops at 01:00:01, a second after the job was due.
func TestSlowCacheDoesNotBlockShutdown(t *testing.T) {
	for name, tc := range map[string]struct {
		lock, release time.Duration
		runs, held    int
		stops         time.Duration
		failed        bool
	}{
		"lock hangs":           {lock: time.Hour, stops: 4 * time.Second, failed: true},
		"lock comes too late":  {lock: 2 * time.Second, stops: 3 * time.Second},
		"release hangs":        {release: time.Hour, runs: 1, held: 2, stops: 4 * time.Second},
		"late lock stays held": {lock: 2 * time.Second, release: time.Hour, held: 2, stops: 8 * time.Second, failed: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				locks, r := useLocks(t), &runs{}
				locks.lockDelay, locks.releaseDelay = tc.lock, tc.release
				var errs []error
				stop := serve(t, cron.Config{OnError: func(_ *core.Info, err error) { errs = append(errs, err) }}, func(a *core.App) {
					a.CRON("@hourly", cron.OnOneRunner(), cron.WithoutOverlapping()).Command(r.Job)
				})
				time.Sleep(time.Hour + time.Second)
				asked := time.Now()
				stop()
				if got := time.Since(asked); got != tc.stops {
					t.Errorf("stopped after %s, want %s", got, tc.stops)
				}
				if len(r.times()) != tc.runs || len(locks.held()) != tc.held {
					t.Errorf("runs = %v, locks = %v: want %d and %d", r.times(), locks.held(), tc.runs, tc.held)
				}
				if failed := len(errs) == 1 && errors.Is(errs[0], context.DeadlineExceeded); failed != tc.failed || len(errs) > 1 {
					t.Errorf("errors = %v", errs)
				}
			})
		})
	}
}

// logged returns the default logger's output of the test.
func logged(t *testing.T) *bytes.Buffer {
	buf, prev := &bytes.Buffer{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// A process killed during a run leaves its lock behind: the log says so.
func TestSkippedRunLogsTheLock(t *testing.T) {
	buf := logged(t)
	synctest.Test(t, func(t *testing.T) {
		locks, r := useLocks(t), &runs{}
		stop := serve(t, cron.Config{}, func(a *core.App) {
			a.CRON("@hourly", cron.WithoutOverlapping()).Command(r.Job)
		})
		time.Sleep(90 * time.Minute)
		synctest.Wait()
		key := locks.taken[0]
		if held, err := locks.lock(t.Context(), key, 24*time.Hour); err != nil || held == nil {
			t.Fatal("the lock is still held")
		}
		time.Sleep(time.Hour)
		stop()
		if len(r.times()) != 1 || strings.Count(buf.String(), "cron job skipped") != 1 || !strings.Contains(buf.String(), key) {
			t.Fatalf("runs = %v, log = %q: want 02:00 skipped with the lock %s", r.times(), buf.String(), key)
		}
	})
}

func TestRunOutlastsItsLimit(t *testing.T) {
	buf := logged(t)
	synctest.Test(t, func(t *testing.T) {
		locks, r := useLocks(t), &runs{takes: 90 * time.Minute}
		routes := func(a *core.App) { a.CRON("@hourly", cron.WithoutOverlappingFor(30*time.Minute)).Command(r.Job) }
		for range 2 {
			defer serve(t, cron.Config{}, routes)()
		}
		time.Sleep(2*time.Hour + 5*time.Minute)
		synctest.Wait()
		if len(r.times()) != 2 { // one on each copy: the lock of 01:00 ended at 01:30
			t.Fatalf("runs = %v, want 01:00 and 02:00", r.times())
		}
		time.Sleep(26 * time.Minute) // the first run ends at 02:30, when the second lock ends too
		synctest.Wait()
		if len(locks.held()) != 1 {
			t.Fatalf("locks = %v: the first run released the lock of the second", locks.held())
		}
	})
	if !strings.Contains(buf.String(), "lost its WithoutOverlapping lock") {
		t.Fatalf("log = %q", buf.String())
	}
}

// The run renews its lock, so a process that dies leaves one that ends within a minute.
func TestOverlapLockIsShort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks, r := useLocks(t), &runs{takes: 90 * time.Minute}
		defer serve(t, cron.Config{}, func(a *core.App) { a.CRON("@hourly", cron.WithoutOverlapping()).Command(r.Job) })()
		for _, after := range []time.Duration{time.Hour + time.Second, 80 * time.Minute} {
			time.Sleep(after)
			synctest.Wait()
			ends := slices.Collect(maps.Values(locks.held()))
			if len(ends) != 1 || time.Until(ends[0]) <= 0 || time.Until(ends[0]) > time.Minute {
				t.Fatalf("the locks end at %v, want within a minute of %v", ends, time.Now())
			}
		}
	})
}

// The cache is down for longer than the lock lasts, and the run goes on.
func TestOverlapLockIsTakenAgain(t *testing.T) {
	buf := logged(t)
	synctest.Test(t, func(t *testing.T) {
		locks, r := useLocks(t), &runs{takes: 90 * time.Minute}
		for range 2 {
			defer serve(t, cron.Config{}, func(a *core.App) { a.CRON("@hourly", cron.WithoutOverlapping()).Command(r.Job) })()
		}
		time.Sleep(70 * time.Minute)
		locks.fail(errors.New("cache down"))
		time.Sleep(10 * time.Minute)
		locks.fail(nil)
		time.Sleep(45 * time.Minute) // 02:05, and the run of 01:00 ends at 02:30
		synctest.Wait()
		if len(r.times()) != 1 {
			t.Fatalf("runs = %v, want only 01:00", r.times())
		}
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		if held := locks.held(); len(held) != 0 {
			t.Errorf("locks = %v after the run", held)
		}
	})
	if got := buf.String(); !strings.Contains(got, "could not renew its lock") || strings.Contains(got, "outlasted") {
		t.Errorf("log = %s", got)
	}
}

func TestTriggerAndLocks(t *testing.T) {
	locks, r := useLocks(t), &runs{}
	app := boot.New(core.App{}, cron.New(cron.Config{OnError: func(*core.Info, error) {}}))
	cmd := app.CRON("@hourly", cron.OnOneRunner(), cron.WithoutOverlapping()).Command(r.Job)
	// Someone asks for each run, so OnOneRunner does not count.
	for range 2 {
		if err := cron.Trigger(t.Context(), app, cmd.Info()); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.times()) != 2 || len(locks.taken) != 2 {
		t.Fatalf("runs = %v, locks = %v", r.times(), locks.taken)
	}
	held, err := locks.lock(t.Context(), locks.taken[0], time.Hour) // another copy runs it
	if err != nil || held == nil {
		t.Fatal("the lock is still held")
	}
	if err := cron.Trigger(t.Context(), app, cmd.Info()); !errors.Is(err, cron.ErrJobRunning) {
		t.Fatalf("Trigger = %v, want ErrJobRunning", err)
	}
	if err := held.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	locks.lostErr = errors.New("cache down")
	if err := cron.Trigger(t.Context(), app, cmd.Info()); err != nil || len(r.times()) != 3 {
		t.Fatalf("Trigger = %v after %d runs, want only a warning: the lock soon ends", err, len(r.times()))
	}
}

func TestLockBuildErrors(t *testing.T) {
	r := &runs{}
	for name, tc := range map[string]struct {
		routes  func(*core.App)
		noCache bool
		want    string
	}{
		"no cache": {func(a *core.App) { a.CRON("@hourly", cron.OnOneRunner()).Command(r.Job) }, true, "go get github.com/go-origo/origo/cache@latest"},
		"overlap": {func(a *core.App) {
			a.CRON("@hourly", cron.Overlap(true), cron.WithoutOverlapping()).Command(r.Job)
		}, false, "contradict"},
		"limit": {func(a *core.App) { a.CRON("@hourly", cron.WithoutOverlappingFor(0)).Command(r.Job) }, false, "WithoutOverlappingFor(0s)"},
		"same job": {func(a *core.App) {
			a.CRON("@hourly", cron.OnOneRunner()).Command(r.Job)
			a.CRON("@hourly", cron.OnOneRunner()).Command(r.Job)
		}, false, "cannot tell them apart"},
		"literals": {func(a *core.App) {
			for range 2 {
				a.CRON("@hourly", cron.WithoutOverlapping()).Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
			}
		}, false, "cannot tell them apart"},
		"other schedule or location": {func(a *core.App) {
			a.CRON("@hourly", cron.OnOneRunner()).Command(r.Job)
			a.CRON("@daily", cron.OnOneRunner()).Command(r.Job)
			a.CRON("@daily", cron.OnOneRunner(), cron.Location(time.FixedZone("EST", -5*3600))).Command(r.Job)
			a.CRON("@daily").Command(r.Job)
		}, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			if !tc.noCache {
				useLocks(t)
			}
			app := boot.New(core.App{}, cron.New(cron.Config{}))
			tc.routes(app)
			err := app.Build()
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "lock_test.go:")) {
				t.Fatalf("Build = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestJobsReportLocks(t *testing.T) {
	useLocks(t)
	r := &runs{}
	app := boot.New(core.App{}, cron.New(cron.Config{Overlap: true}))
	app.CRON("@daily", cron.WithoutOverlapping()).Command(r.Job)
	jobs, err := cron.Jobs(app)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].OnOneRunner || !jobs[0].WithoutOverlapping || jobs[0].Overlap {
		t.Fatalf("jobs = %+v", jobs)
	}
}

// A lock says nothing of its holder: ClearLocks also takes it from a run in progress,
// so that another copy starts the job a second time.
func TestClearLocksFreesARunningJob(t *testing.T) {
	buf := logged(t)
	synctest.Test(t, func(t *testing.T) {
		locks, r := useLocks(t), &runs{takes: 90 * time.Minute}
		var infos []*core.Info
		routes := func(a *core.App) {
			infos = append(infos, a.CRON("@hourly", cron.OnOneRunner(), cron.WithoutOverlapping()).Command(r.Job).Info())
		}
		defer serve(t, cron.Config{}, routes)()
		time.Sleep(time.Minute)
		app := boot.New(core.App{}, cron.New(cron.Config{}))
		routes(app)
		defer serve(t, cron.Config{}, routes)()
		time.Sleep(time.Hour)
		synctest.Wait()

		own := infos[1]
		if got, err := cron.Locked(t.Context(), app); err != nil || !slices.Equal(got, []*core.Info{own}) {
			t.Fatalf("Locked = %v, %v", got, err)
		}
		if got, err := cron.ClearLocks(t.Context(), app, infos[0]); err != nil || len(got) != 0 {
			t.Fatalf("ClearLocks of another job = %v, %v", got, err)
		}
		if got, err := cron.ClearLocks(t.Context(), app, own); err != nil || !slices.Equal(got, []*core.Info{own}) {
			t.Fatalf("ClearLocks = %v, %v", got, err)
		}
		if got, err := cron.ClearLocks(t.Context(), app); err != nil || len(got) != 0 {
			t.Fatalf("a second ClearLocks = %v, %v", got, err)
		}
		if held := locks.held(); len(held) != 1 {
			t.Fatalf("locks = %v, want that of OnOneRunner", held)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if len(r.times()) != 2 {
			t.Fatalf("runs = %v, want 01:00 and 02:00", r.times())
		}
	})
	if n := strings.Count(buf.String(), "lost its WithoutOverlapping lock"); n != 1 {
		t.Fatalf("%d warnings: %s", n, buf.String())
	}
}

// The limit is for each call: a slow cache that answers does not keep the locks of the
// last jobs, and one that hangs ends the command at the first.
func TestClearLocksSlowCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks, r := useLocks(t), &runs{}
		app := boot.New(core.App{}, cron.New(cron.Config{}))
		var last *core.Info
		for minute := range 10 {
			last = app.CRON(strconv.Itoa(minute)+" * * * *", cron.WithoutOverlapping()).Command(r.Job).Info()
		}
		r.then = func() { // during the run, which holds its lock
			locks.heldDelay = time.Second
			if got, err := cron.ClearLocks(t.Context(), app); err != nil || !slices.Equal(got, []*core.Info{last}) {
				t.Errorf("ClearLocks = %v, %v", got, err)
			}
			locks.heldDelay = time.Hour
			start := time.Now()
			if _, err := cron.Locked(t.Context(), app); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 5*time.Second {
				t.Errorf("Locked = %v after %s", err, time.Since(start))
			}
		}
		if err := cron.Trigger(t.Context(), app, last); err != nil {
			t.Fatal(err)
		}
	})
}

func TestClearLocksErrors(t *testing.T) {
	locks := useLocks(t)
	locks.err = errors.New("cache down")
	app := boot.New(core.App{}, cron.New(cron.Config{}))
	app.CRON("@daily", cron.WithoutOverlapping()).Command((&runs{}).Job)
	for name, f := range map[string]func(context.Context, cron.App) ([]*core.Info, error){"Locked": cron.Locked, "ClearLocks": func(ctx context.Context, app cron.App) ([]*core.Info, error) { return cron.ClearLocks(ctx, app) }} {
		if _, err := f(t.Context(), app); !errors.Is(err, locks.err) || !strings.Contains(err.Error(), "runs.Job (@daily)") {
			t.Errorf("%s = %v, want the job and the error of the cache", name, err)
		}
		if _, err := f(t.Context(), nil); err == nil {
			t.Errorf("%s of a nil app succeeded", name)
		}
	}
	runlock.Clear = nil // an older origo/cache
	if _, err := cron.ClearLocks(t.Context(), app); err == nil || !strings.Contains(err.Error(), "go get") {
		t.Errorf("ClearLocks = %v", err)
	}
}

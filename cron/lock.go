package cron

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/runlock"
)

type (
	oneRunnerKey    struct{}
	overlapLimitKey struct{}
)

// lockTimeout bounds the calls to the cache before and after a run. It is shorter
// than web's ShutdownTimeout.
const lockTimeout = 5 * time.Second

// The lock of WithoutOverlapping is a short one that the run renews, so that it soon ends
// when the process dies.
const (
	overlapTTL   = time.Minute
	overlapRenew = 20 * time.Second
)

// OnOneRunner lets one copy of the app run the job at each scheduled time:
//
//	a.Cron("0 17 * * 5", cron.OnOneRunner()).Command(reports.Weekly)
//
// The first copy to reach the time takes a lock in origo/cache, which the app must
// import, and the others skip that run. So the copies need a cache store they share,
// such as Redis or PostgreSQL: the memory store is each process's own, so there every
// copy runs the job. The app warns about it when it starts, unless APP_ENV is local or
// testing, and so do schedule:list and deploy:check. The lock stays for an hour after the
// run started, so that a copy with a slow clock does not run the job again. When the
// cache fails the job does not run, and Config.OnError gets the error.
//
// An @every job runs once per interval of the clock (@every 5m: from :00 to :05,
// from :05 to :10, ...), as copies count their intervals from different starts.
//
// It is a lock, not a guarantee: a copy that dies during the run loses it. For work
// that must survive, let the command dispatch a queued job. It does not stop a long
// run from overlapping the next one: add WithoutOverlapping. Trigger and
// schedule:run ignore it, since someone asked for that run.
//
// The copies know a job by its function and schedule, so Build fails when two jobs
// have the same ones. Function literals have no name: schedule named functions.
// Different apps on one cache store need their own CACHE_PREFIX, and so do the staging and
// the production of one app, or a job of one takes the place of the same job of the other.
func OnOneRunner() core.CronOption {
	return core.NewCronOption(channel.Key{}, oneRunnerKey{}, true)
}

// WithoutOverlapping skips a run while an earlier run of the job is in progress, on
// any copy of the app, where Overlap(false) only looks at its own process. Trigger
// then returns ErrJobRunning. The run holds a lock in origo/cache, which the app must
// import, on a store the copies share: see OnOneRunner.
//
// The lock ends with the run. It lasts for a minute and the run renews it, so when the
// process is killed the job is free again within a minute. After 24 hours the run no
// longer renews it, so that one that hangs does not block the job forever:
// WithoutOverlappingFor sets another limit, and schedule:clear-cache releases the lock at
// once: see ClearLocks. Each skipped run logs the key of the lock.
func WithoutOverlapping() core.CronOption { return WithoutOverlappingFor(24 * time.Hour) }

// WithoutOverlappingFor is WithoutOverlapping with a lock that ends after d even if the
// run is still in progress:
//
//	a.Cron("*/5 * * * *", cron.WithoutOverlappingFor(time.Hour)).Command(feeds.Import)
//
// d must be longer than the longest run: another copy may start the job once the
// lock ends, and the run that outlasted it logs a warning.
func WithoutOverlappingFor(d time.Duration) core.CronOption {
	return core.NewCronOption(channel.Key{}, overlapLimitKey{}, d)
}

// ClearLocks releases the WithoutOverlapping locks of these jobs, or of every job of the
// app without any, and returns the jobs that had one, also with an error, which stops it.
// The command schedule:clear-cache calls it:
//
//	origo schedule:clear-cache feeds.Import
//
// It is for a run that hangs and keeps its lock: that of a killed process ends within a
// minute by itself. A run still in progress loses its lock too and does not take it again,
// so another copy may start the job a second time, and the run logs a warning at its end.
// The locks of OnOneRunner stay.
func ClearLocks(ctx context.Context, app App, jobs ...*core.Info) ([]*core.Info, error) {
	return overlapLocks(ctx, app, runlock.Clear, jobs)
}

// Locked returns the jobs whose WithoutOverlapping lock is held, by a run on any copy
// of the app or by one that was killed. schedule:list marks them.
func Locked(ctx context.Context, app App) ([]*core.Info, error) {
	return overlapLocks(ctx, app, runlock.IsHeld, nil)
}

// overlapLocks returns the jobs for whose overlap lock f reports true, out of only or, when
// that is empty, of all.
func overlapLocks(ctx context.Context, app App, f func(context.Context, string) (bool, error), only []*core.Info) ([]*core.Info, error) {
	s, err := scheduler(app)
	if err != nil {
		return nil, err
	}
	var found []*core.Info
	for _, j := range s.jobs {
		if j.locks.limit == 0 || len(only) > 0 && !slices.Contains(only, j.cmd) {
			continue
		}
		if f == nil {
			return nil, errors.New("cron: this version of origo/cache cannot show or clear locks: go get github.com/go-origo/origo/cache@latest")
		}
		// One limit per call: the time for all of them grows with the jobs.
		callCtx, cancel := context.WithTimeout(s.built.AppContext(channel.Key{}, ctx), lockTimeout)
		ok, err := f(callCtx, j.locks.overlapName())
		cancel()
		if err != nil {
			return found, fmt.Errorf("cron: the cache failed on the lock of %s (%s): %w", cmp.Or(j.cmd.Func, j.cmd.String()), j.sched, err)
		}
		if ok {
			found = append(found, j.cmd)
		}
	}
	return found, nil
}

// locks are the locks a job takes in origo/cache.
type locks struct {
	key       string
	oneRunner bool
	limit     time.Duration // of a run with WithoutOverlapping, 0 without it
}

func (l locks) used() bool { return l.oneRunner || l.limit > 0 }

func jobLocks(cmd *core.Info, loc *time.Location) (locks, error) {
	var l locks
	l.oneRunner, _ = channel.Setting[bool](cmd, oneRunnerKey{})
	limit, ok := channel.Setting[time.Duration](cmd, overlapLimitKey{})
	if ok && limit <= 0 {
		return l, fmt.Errorf("cron.WithoutOverlappingFor(%s): use a duration longer than the longest run", limit)
	}
	l.limit = limit
	if !l.used() {
		return l, nil
	}
	if runlock.Lock == nil {
		return l, errors.New("cron.OnOneRunner and cron.WithoutOverlapping keep their locks in origo/cache: import github.com/go-origo/origo/cache, or update it: go get github.com/go-origo/origo/cache@latest")
	}
	if overlap, _ := channel.Setting[bool](cmd, overlapKey{}); overlap && ok {
		return l, errors.New("cron.Overlap(true) and cron.WithoutOverlapping contradict each other: remove one")
	}
	l.key = "cron:" + cmp.Or(cmd.Func, cmd.String()) + ":" + cmd.Address("cron") + ":" + loc.String()
	return l, nil
}

// overlapName and runnerName are the names of the locks.
func (l locks) overlapName() string { return l.key + ":overlap" }

func (l locks) runnerName(slot time.Time) string {
	return l.key + ":" + strconv.FormatInt(slot.UnixNano(), 10)
}

// slot is the scheduled time that a tick which fired at firedAt stands for, the same
// on every copy of the app.
func (j *job) slot(next, firedAt time.Time) time.Time {
	if j.sched.every > 0 {
		return firedAt.Truncate(j.sched.every)
	}
	return next
}

// runLocked runs j, which the caller acquired, holding the locks its options ask
// for. A zero slot, from Trigger, skips the lock of OnOneRunner. It returns
// ErrJobRunning when another copy of the app has a lock.
func (s *Scheduler) runLocked(ctx context.Context, j *job, slot time.Time) (err error) {
	if !j.locks.used() {
		return s.runJob(ctx, j)
	}
	// A canceled lock call could leave the lock behind, taken by nobody.
	lockCtx := s.built.AppContext(channel.Key{}, context.WithoutCancel(ctx))
	taken, ok, err := j.lock(lockCtx, slot)
	if err != nil {
		err = fmt.Errorf("cron: the job did not run, its lock failed: %w", err)
		s.reportError(ctx, j.cmd, err, core.Internal)
		return err
	}
	if !ok {
		return ErrJobRunning
	}
	if ctx.Err() != nil { // the app began to stop while the cache answered
		if err := giveBack(lockCtx, taken.overlap, taken.runner); err != nil {
			s.reportError(ctx, j.cmd, fmt.Errorf("cron: the job did not run, but its lock may stay: %w", err), core.Internal)
		}
		return ctx.Err()
	}
	if taken.overlap == nil {
		return s.runJob(ctx, j)
	}
	stop := j.keep(lockCtx, taken.overlap)
	defer func() {
		attrs := []any{"command", j.cmd.String(), "schedule", j.sched.String()}
		switch failed := giveBack(lockCtx, stop()); {
		case errors.Is(failed, runlock.ErrLost):
			slog.WarnContext(ctx, "cron job lost its WithoutOverlapping lock, by outlasting the limit or to schedule:clear-cache: another run may have started", append(attrs, "limit", j.locks.limit)...)
		case failed != nil:
			slog.WarnContext(ctx, "cron job ran, but its lock was not released: it ends within a minute", append(attrs, "error", failed)...)
		}
	}()
	return s.runJob(ctx, j)
}

// keep renews the overlap lock while the job runs, for at most the limit of the job. stop
// ends that and returns the lock to release.
func (j *job) keep(ctx context.Context, held *runlock.Held) (stop func() *runlock.Held) {
	ctx, cancel := context.WithCancel(ctx)
	ends := time.Now().Add(j.locks.limit)
	until := time.Now().Add(min(overlapTTL, j.locks.limit)) // the lock ends then unless it is renewed
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(overlapRenew)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			left := time.Until(ends)
			if left <= 0 {
				return
			}
			start, ttl := time.Now(), min(overlapTTL, left)
			next, err := j.renew(ctx, held, ttl, !start.Before(until))
			switch {
			case errors.Is(err, runlock.ErrLost):
				return // schedule:clear-cache released it, or another copy took it
			case err == nil:
				held, until = next, start.Add(ttl)
			case ctx.Err() == nil:
				slog.WarnContext(ctx, "cron job could not renew its lock, which it tries again", "command", j.cmd.String(), "schedule", j.sched.String(), "error", err)
			}
		}
	}()
	return func() *runlock.Held {
		cancel()
		<-done
		return held
	}
}

// renew extends held. One that expired, while the cache was down, is taken again unless
// another copy was faster.
func (j *job) renew(ctx context.Context, held *runlock.Held, ttl time.Duration, expired bool) (*runlock.Held, error) {
	ctx, cancel := context.WithTimeout(ctx, lockTimeout)
	defer cancel()
	err := held.Refresh(ctx, ttl)
	if !expired || !errors.Is(err, runlock.ErrLost) {
		return held, err
	}
	again, err := runlock.Lock(ctx, j.locks.overlapName(), ttl)
	if again == nil {
		return held, err
	}
	return again, nil
}

// warnMemory tells that the locks of the jobs do not reach the other copies of the app.
func (s *Scheduler) warnMemory(ctx context.Context) {
	ctx = s.built.AppContext(channel.Key{}, ctx)
	env, _ := core.AppValue(ctx, channel.AppEnvKey{})
	if env == "local" || env == "testing" || runlock.Shared == nil || runlock.Shared(ctx) {
		return
	}
	for _, j := range s.jobs {
		if j.locks.used() {
			slog.WarnContext(ctx, "cron: the memory cache keeps locks in one process: every copy of the app runs the OnOneRunner jobs, and WithoutOverlapping does not see the other copies. Set CACHE_DRIVER to a store they share, unless the app runs as one copy")
			return
		}
	}
}

// taken releases the locks a run took, nil for one it does not use. The lock of
// OnOneRunner is only released when the run does not start.
type taken struct{ overlap, runner *runlock.Held }

// lock takes the locks of j. It reports false when another copy of the app has one
// of them.
func (j *job) lock(ctx context.Context, slot time.Time) (t taken, ok bool, err error) {
	lockCtx, cancel := context.WithTimeout(ctx, lockTimeout)
	defer cancel()
	// The overlap lock comes first: a time at which an earlier run is in progress
	// stays open for a copy that reaches it later.
	if j.locks.limit > 0 {
		name := j.locks.overlapName()
		if t.overlap, err = runlock.Lock(lockCtx, name, min(overlapTTL, j.locks.limit)); err != nil {
			return taken{}, false, err
		}
		if t.overlap == nil {
			if !slot.IsZero() {
				slog.InfoContext(ctx, "cron job skipped: another run holds its WithoutOverlapping lock",
					"command", j.cmd.String(), "schedule", j.sched.String(), "lock", name)
			}
			return taken{}, false, nil
		}
	}
	if j.locks.oneRunner && !slot.IsZero() {
		// The other copies reach an @every interval until its end.
		t.runner, err = runlock.Lock(lockCtx, j.locks.runnerName(slot), time.Hour+j.sched.every)
		if err != nil || t.runner == nil {
			return taken{}, false, errors.Join(err, giveBack(ctx, t.overlap))
		}
	}
	return t, true, nil
}

// giveBack releases the locks that are not nil.
func giveBack(ctx context.Context, locks ...*runlock.Held) error {
	ctx, cancel := context.WithTimeout(ctx, lockTimeout)
	defer cancel()
	var errs []error
	for _, held := range locks {
		if held != nil {
			errs = append(errs, held.Release(ctx))
		}
	}
	return errors.Join(errs...)
}

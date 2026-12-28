package cron

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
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

// OnOneRunner lets one copy of the app run the job at each scheduled time:
//
//	a.Cron("0 17 * * 5", cron.OnOneRunner()).Command(reports.Weekly)
//
// The first copy to reach the time takes a lock in origo/cache, which the app must
// import, and the others skip that run. So the copies need a cache store they share,
// such as Redis or PostgreSQL: the memory store is each process's own, and
// schedule:list and deploy:check warn about it. The lock stays for an hour after the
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
func OnOneRunner() core.CronOption {
	return core.NewCronOption(channel.Key{}, oneRunnerKey{}, true)
}

// WithoutOverlapping skips a run while an earlier run of the job is in progress, on
// any copy of the app, where Overlap(false) only looks at its own process. Trigger
// then returns ErrJobRunning. The run holds a lock in origo/cache, which the app must
// import, on a store the copies share: see OnOneRunner.
//
// The lock ends with the run, or after 24 hours if the process died during it.
// WithoutOverlappingFor sets another limit.
func WithoutOverlapping() core.CronOption { return WithoutOverlappingFor(24 * time.Hour) }

// WithoutOverlappingFor is WithoutOverlapping with a lock that ends after d if the
// process died during the run:
//
//	a.Cron("*/5 * * * *", cron.WithoutOverlappingFor(time.Hour)).Command(feeds.Import)
//
// d must be longer than the longest run: another copy may start the job once the
// lock ends, and the run that outlasted it logs a warning.
func WithoutOverlappingFor(d time.Duration) core.CronOption {
	return core.NewCronOption(channel.Key{}, overlapLimitKey{}, d)
}

// locks are the locks a job takes in origo/cache.
type locks struct {
	key       string
	oneRunner bool
	limit     time.Duration // of WithoutOverlapping, 0 without it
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
		return l, errors.New("cron.OnOneRunner and cron.WithoutOverlapping keep their locks in origo/cache: import github.com/go-origo/origo/cache")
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
	release, err := j.lock(lockCtx, slot)
	if err != nil {
		err = fmt.Errorf("cron: the job did not run, its lock failed: %w", err)
		s.reportError(ctx, j.cmd, err)
		return err
	}
	if release == nil {
		return ErrJobRunning
	}
	defer func() {
		failed := release(lockCtx)
		if errors.Is(failed, runlock.ErrLost) {
			slog.WarnContext(ctx, "cron job outlasted its WithoutOverlapping limit: another run may have started",
				"command", j.cmd.String(), "schedule", j.sched.String(), "limit", j.locks.limit)
			return
		}
		if failed != nil {
			failed = fmt.Errorf("cron: the job ran, but its lock may stay for %s: %w", j.locks.limit, failed)
			s.reportError(ctx, j.cmd, failed)
			if err == nil {
				err = failed
			}
		}
	}()
	return s.runJob(ctx, j)
}

// lock takes the locks of j. It returns a nil release when another copy of the app
// has one of them.
func (j *job) lock(ctx context.Context, slot time.Time) (release func(context.Context) error, err error) {
	release = func(context.Context) error { return nil }
	// The overlap lock comes first: a time at which an earlier run is in progress
	// stays open for a copy that reaches it later.
	if j.locks.limit > 0 {
		if release, err = runlock.Lock(ctx, j.locks.overlapName(), j.locks.limit); err != nil || release == nil {
			return nil, err
		}
	}
	if j.locks.oneRunner && !slot.IsZero() {
		// Never released. The other copies reach an @every interval until its end.
		won, err := runlock.Lock(ctx, j.locks.runnerName(slot), time.Hour+j.sched.every)
		if err != nil || won == nil {
			return nil, errors.Join(err, release(ctx))
		}
	}
	return release, nil
}

// Package cron is the scheduled job channel. Commands configured with Cron run on
// their schedules when Serve executes, and can be invoked immediately with Trigger.
package cron

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// ErrJobRunning is returned by Trigger when the job has reached its concurrent run
// limit, or when a WithoutOverlapping job runs on another copy of the app.
var ErrJobRunning = errors.New("cron: job is already running")

// Config configures the cron channel.
type Config struct {
	// Location sets the timezone used for 5-field cron expressions (default: time.UTC).
	Location *time.Location
	// Overlap allows up to 16 simultaneous runs per job in this process. Ticks at
	// capacity are skipped. A job with WithoutOverlapping never overlaps.
	Overlap bool
	// OnError receives the original execution error, declared failures included. Nil logs
	// it with log/slog, and reports it as origo.Config.Errors says when the job did not
	// declare it.
	OnError func(cmd *core.Info, err error)
}

type (
	locationKey struct{}
	overlapKey  struct{}
)

// Location overrides Config.Location for a job or a branch of jobs:
// Cron("0 9 * * *", cron.Location(rome)). loc must not be nil. It changes
// calendar schedules (5-field, @daily, ...), not @every intervals.
func Location(loc *time.Location) core.CronOption {
	return core.NewCronOption(channel.Key{}, locationKey{}, loc)
}

// Overlap overrides Config.Overlap for a job or a branch of jobs:
// Cron("@every 1m", cron.Overlap(true)). It also governs Trigger's ErrJobRunning.
func Overlap(allow bool) core.CronOption {
	return core.NewCronOption(channel.Key{}, overlapKey{}, allow)
}

// App is any application created by origo.New or origo.Run.
type App interface {
	Channel(channel.Key, string) (core.Channel, error)
}

// Scheduler runs commands configured with Cron on schedule.
type Scheduler struct {
	given    Config // what New received
	cfg      Config
	jobs     []*job
	byInfo   map[*core.Info]*job
	built    *core.Built
	attached bool
}

type job struct {
	cmd     *core.Info
	sched   *Schedule
	overlap bool
	locks   locks
	running atomic.Int32
}

// New constructs a cron channel with the given configuration.
func New(cfg Config) *Scheduler {
	given := cfg
	if cfg.Location == nil {
		cfg.Location = time.UTC
	}
	return &Scheduler{given: given, cfg: cfg}
}

// Config returns the configuration New received, before its defaults. origo.New reads it to
// apply the environment and Options.Configure to a copy.
func (s *Scheduler) Config(channel.Key) Config { return s.given }

// Name returns "cron".
func (*Scheduler) Name() string { return "cron" }

// Attach validates schedules and plans all cron commands during Build.
func (s *Scheduler) Attach(_ channel.Key, b *core.Built) error {
	if b == nil {
		return errors.New("cron: nil built state")
	}
	loc := s.cfg.Location
	if loc == nil {
		loc = time.UTC
	}
	var (
		errs   []error
		jobs   []*job
		byInfo = make(map[*core.Info]*job, len(b.Commands))
		locked = map[string]string{}
	)
	for _, cmd := range b.Commands {
		spec := cmd.Address("cron")
		if spec == "" {
			continue
		}
		if cmd.Stream {
			errs = append(errs, fmt.Errorf("%s: cron can't run a stream command", cmd.At))
			continue
		}

		var failed bool
		jobLoc, overlap, err := jobSettings(cmd, loc, s.cfg.Overlap)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", cmd.At, err))
			continue
		}
		locks, err := jobLocks(cmd, jobLoc)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", cmd.At, err))
			failed = true
		}
		sched, err := ParseSchedule(spec)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: invalid cron schedule %q: %w", cmd.At, spec, err))
			failed = true
		} else if sched.every > 0 && sched.every < time.Millisecond {
			errs = append(errs, fmt.Errorf("%s: cron interval must be at least 1ms", cmd.At))
			failed = true
		} else {
			sched.loc = jobLoc
			if sched.Next(time.Now().In(jobLoc)).IsZero() {
				errs = append(errs, fmt.Errorf("%s: cron schedule %q never triggers", cmd.At, spec))
				failed = true
			}
		}
		if err := cmd.CheckZeroInput(channel.Key{}, "cron"); err != nil {
			errs = append(errs, fmt.Errorf("%s: cron command cannot run without input: %w", cmd.At, err))
			failed = true
		}
		if failed {
			continue
		}
		if locks.used() {
			if prev, exists := locked[locks.key]; exists {
				errs = append(errs, fmt.Errorf("%s: the same command and schedule are at %s: OnOneRunner and WithoutOverlapping cannot tell them apart; use two named functions", cmd.At, prev))
				continue
			}
			locked[locks.key] = cmd.At
		}
		j := &job{cmd: cmd, sched: sched, overlap: overlap && locks.limit == 0, locks: locks}
		jobs = append(jobs, j)
		byInfo[cmd] = j
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	s.jobs = jobs
	s.byInfo = byInfo
	s.built = b
	s.attached = true
	return nil
}

func jobSettings(cmd *core.Info, loc *time.Location, overlap bool) (*time.Location, bool, error) {
	if l, ok := channel.Setting[*time.Location](cmd, locationKey{}); ok {
		if l == nil {
			return nil, false, errors.New("cron.Location is a nil *time.Location")
		}
		loc = l
	}
	if o, ok := channel.Setting[bool](cmd, overlapKey{}); ok {
		overlap = o
	}
	return loc, overlap, nil
}

// Serve runs all scheduled jobs until ctx is canceled and waits for active jobs to finish.
func (s *Scheduler) Serve(_ channel.Key, ctx context.Context) error {
	if !s.attached {
		return errors.New("cron: Serve before Build")
	}
	if len(s.jobs) == 0 {
		<-ctx.Done()
		return nil
	}
	s.warnMemory(ctx)
	var wg sync.WaitGroup
	for _, j := range s.jobs {
		wg.Go(func() {
			s.runLoop(ctx, &wg, j)
		})
	}
	wg.Wait()
	return nil
}

func (j *job) acquire() bool {
	limit := int32(1)
	if j.overlap {
		limit = 16
	}
	for running := j.running.Load(); running < limit; running = j.running.Load() {
		if j.running.CompareAndSwap(running, running+1) {
			return true
		}
	}
	return false
}

func (s *Scheduler) runLoop(ctx context.Context, wg *sync.WaitGroup, j *job) {
	if ctx.Err() != nil {
		return
	}
	next := j.sched.Next(time.Now())
	if next.IsZero() {
		return
	}
	timer := time.NewTimer(max(time.Until(next), 0))
	defer timer.Stop()
	for {
		var firedAt time.Time
		select {
		case <-ctx.Done():
			return
		case firedAt = <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}
		if j.acquire() {
			slot := j.slot(next, firedAt)
			wg.Go(func() {
				defer j.running.Add(-1)
				_ = s.runLocked(ctx, j, slot)
			})
		}
		base := firedAt
		// Prevent double-firing the same calendar minute if the wall clock steps backward.
		if j.sched.every == 0 && next.After(base) {
			base = next
		}
		next = j.sched.Next(base)
		if next.IsZero() {
			return
		}
		timer.Reset(max(time.Until(next), 0))
	}
}

// Job is a command the app's scheduler runs.
type Job struct {
	Command *core.Info
	// Schedule is in the job's location: Config.Location, or Location on the job.
	Schedule *Schedule
	Overlap  bool
	// OnOneRunner and WithoutOverlapping report the options of those names.
	OnOneRunner, WithoutOverlapping bool
}

// Jobs returns the jobs of the app's cron channel, in registration order.
func Jobs(app App) ([]Job, error) {
	s, err := scheduler(app)
	if err != nil {
		return nil, err
	}
	out := make([]Job, len(s.jobs))
	for i, j := range s.jobs {
		out[i] = Job{
			Command: j.cmd, Schedule: j.sched, Overlap: j.overlap,
			OnOneRunner: j.locks.oneRunner, WithoutOverlapping: j.locks.limit > 0,
		}
	}
	return out, nil
}

func scheduler(app App) (*Scheduler, error) {
	if app == nil {
		return nil, errors.New("cron: app is nil")
	}
	ch, err := app.Channel(channel.Key{}, "cron")
	if err != nil {
		return nil, err
	}
	s, ok := ch.(*Scheduler)
	if !ok || s == nil {
		return nil, fmt.Errorf("cron: the app's cron channel is %T, not *cron.Scheduler", ch)
	}
	return s, nil
}

// Trigger executes a single cron command immediately through the cron channel pipeline.
// It respects WithoutOverlapping, with ErrJobRunning, and ignores OnOneRunner.
func Trigger(ctx context.Context, app App, info *core.Info) error {
	if ctx == nil {
		return errors.New("cron: context is nil")
	}
	if info == nil {
		return errors.New("cron: command is nil")
	}
	s, err := scheduler(app)
	if err != nil {
		return err
	}
	j := s.byInfo[info]
	if j == nil {
		return fmt.Errorf("cron: command %s is not registered on the cron channel", info)
	}
	if !j.acquire() {
		return ErrJobRunning
	}
	defer j.running.Add(-1)
	return s.runLocked(ctx, j, time.Time{})
}

func (s *Scheduler) runJob(ctx context.Context, j *job) error {
	at, cause := ctx, error(nil)
	_, err := j.cmd.Run(channel.Key{}, ctx, "cron", channel.Request{
		OnError: func(ctx context.Context, err error) { at, cause = ctx, err },
	})
	if cause != nil {
		s.reportError(at, j.cmd, cause, err)
	}
	return err
}

// reportError handles the error of a job. public is what other channels would show for it.
func (s *Scheduler) reportError(ctx context.Context, cmd *core.Info, err, public error) {
	if s.cfg.OnError != nil {
		// A panicking handler must not crash the scheduler goroutine or Trigger's caller.
		defer func() {
			if p := recover(); p != nil {
				slog.ErrorContext(ctx, "cron OnError panicked", "command", cmd.String(), "panic", p)
			}
		}()
		s.cfg.OnError(cmd, err)
		return
	}
	const msg = "cron job failed"
	if e, ok := errors.AsType[*core.Error](public); ok && e.Base() != core.CategoryInternal {
		slog.ErrorContext(ctx, msg, "command", cmd.String(), "schedule", cmd.Address("cron"), "error", err)
		return
	}
	cmd.ReportFailure(channel.Key{}, ctx, "cron", msg, err, "schedule", cmd.Address("cron"))
}

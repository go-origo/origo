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

	"github.com/gowuwu/gowuwu/core"
	"github.com/gowuwu/gowuwu/internal/channel"
)

// ErrJobRunning is returned by Trigger when the job is already running and Config.Overlap is false.
var ErrJobRunning = errors.New("cron: job is already running")

// Config configures the cron channel.
type Config struct {
	// Location sets the timezone used for 5-field cron expressions (default: time.UTC).
	Location *time.Location
	// Overlap permits concurrent runs of the same job when a prior tick is still running.
	Overlap bool
	// OnError handles failed job executions (default: logs via slog.ErrorContext).
	OnError func(cmd *core.Info, err error)
}

// App is any application created by core.New.
type App interface {
	Channel(channel.Key, string) (core.Channel, error)
}

// Scheduler runs commands configured with Cron on schedule.
type Scheduler struct {
	cfg      Config
	jobs     []*job
	byInfo   map[*core.Info]*job
	attached bool
}

type job struct {
	cmd     *core.Info
	sched   *Schedule
	running atomic.Bool
}

// New constructs a cron channel with the given configuration.
func New(cfg Config) *Scheduler {
	if cfg.Location == nil {
		cfg.Location = time.UTC
	}
	return &Scheduler{cfg: cfg}
}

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
	)
	now := time.Now().In(loc)
	for _, cmd := range b.Commands {
		spec := cmd.Address("cron")
		if spec == "" {
			continue
		}
		view, ok := cmd.For("cron")
		if !ok {
			continue
		}
		var failed bool
		sched, err := ParseSchedule(spec)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: invalid cron schedule %q: %w", cmd.At, spec, err))
			failed = true
		} else {
			sched.loc = loc
			if sched.Next(now).IsZero() {
				errs = append(errs, fmt.Errorf("%s: cron schedule %q never triggers", cmd.At, spec))
				failed = true
			}
		}
		for _, f := range view.Fields {
			if f.Required && f.Normal("cron") {
				errs = append(errs, fmt.Errorf("%s: cron command cannot require input field %q", cmd.At, f.Name))
				failed = true
			}
		}
		if failed {
			continue
		}
		j := &job{cmd: cmd, sched: sched}
		jobs = append(jobs, j)
		byInfo[cmd] = j
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	s.jobs = jobs
	s.byInfo = byInfo
	s.attached = true
	return nil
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
	var wg sync.WaitGroup
	for _, j := range s.jobs {
		wg.Go(func() {
			s.runLoop(ctx, &wg, j)
		})
	}
	wg.Wait()
	return nil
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
		if s.cfg.Overlap || j.running.CompareAndSwap(false, true) {
			wg.Go(func() {
				if !s.cfg.Overlap {
					defer j.running.Store(false)
				}
				_ = s.runJob(ctx, j)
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

// Trigger executes a single cron command immediately through the cron channel pipeline.
func Trigger(ctx context.Context, app App, info *core.Info) error {
	if ctx == nil {
		return errors.New("cron: context is nil")
	}
	if app == nil {
		return errors.New("cron: app is nil")
	}
	if info == nil {
		return errors.New("cron: command is nil")
	}
	ch, err := app.Channel(channel.Key{}, "cron")
	if err != nil {
		return err
	}
	s, ok := ch.(*Scheduler)
	if !ok || s == nil {
		return fmt.Errorf("cron: the app's cron channel is %T, not *cron.Scheduler", ch)
	}
	j := s.byInfo[info]
	if j == nil {
		return fmt.Errorf("cron: command %s is not registered on the cron channel", info)
	}
	if !s.cfg.Overlap {
		if !j.running.CompareAndSwap(false, true) {
			return ErrJobRunning
		}
		defer j.running.Store(false)
	}
	return s.runJob(ctx, j)
}

func (s *Scheduler) runJob(ctx context.Context, j *job) error {
	_, err := j.cmd.Run(channel.Key{}, ctx, "cron", channel.Request{})
	if err != nil {
		s.reportError(ctx, j.cmd, err)
	}
	return err
}

func (s *Scheduler) reportError(ctx context.Context, cmd *core.Info, err error) {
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
	slog.ErrorContext(ctx, "cron job failed", "command", cmd.String(), "schedule", cmd.Address("cron"), "error", err)
}

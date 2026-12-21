// Package queue runs origo commands as background jobs, stored by River
// (https://riverqueue.com) in the PostgreSQL database of the app's origo/database.
//
// A job is a command bound to the queue channel, with a typed name:
//
//	// package emails
//	var Welcome = queue.Job[WelcomeInput]("emails.welcome")
//
//	func SendWelcome(ctx context.Context, in WelcomeInput) (core.NoOutput, core.NoErrors) { ... }
//
//	// config: the channel
//	Channels: []core.Channel{queue.New()}
//
//	// routes.Register
//	a.Queue("emails.welcome", queue.Attempts(5)).Command(emails.SendWelcome)
//
//	// any command
//	err := emails.Welcome.Dispatch(ctx, emails.WelcomeInput{UserID: id}, queue.Delay(time.Minute))
//
// Dispatch checks the input's validation rules, so a bad one fails the caller and
// never reaches a worker. Inside db.Transaction the job joins the transaction: a
// rollback drops it, and no worker sees it before the commit. The worker runs the
// command through its queue view: Before hooks, middleware (With and WithQueue),
// resolvers and validation. An InTransform or Validate method runs only there. The input is stored as plain JSON: dispatch the ID of a
// record, never a secret.
//
// # Tables
//
// A migration without a transaction, which River's own steps need, creates its tables,
// and a new one that calls Migrate again updates them when a release of this package
// says so:
//
//	migrate.Migration{Name: "2026_01_02_150405_create_queue_tables", Run: queue.Migrate, NoTransaction: true}
//
// # Workers
//
// The app works its queues whenever it serves, next to HTTP and the other channels.
// QUEUE_QUEUES names them with the jobs each runs at once: "default=5,mail=2". A
// queue with 0 is only dispatched to, for another process to work: serve HTTP with
// QUEUE_QUEUES=default=0 and run workers apart, with the queue:work command that
// Console adds: embed queue.Console[App] in the app type. Every queue a job uses must be named, so that none is forgotten.
// Workers and jobs share the pool of origo/database: keep DATABASE_MAX_CONNECTIONS above
// the number of jobs that run at once, or jobs that need a second connection inside a
// transaction can wait for each other. On shutdown running jobs get QUEUE_SHUTDOWN_TIMEOUT to finish before
// their context is canceled.
//
// # Failures
//
// A job runs at least once: make it idempotent, since a worker that dies after its
// side effects leaves the job to be run again. A failed job is retried with a growing
// delay until it used up its Attempts. An error of category invalid is final, since
// the same input fails again, as is one from Discard; Snooze runs the job later without
// using up an attempt. The queue:failed and queue:retry commands of Console list and
// rerun what is left. The error text is stored with the job.
//
// Tests record the dispatched jobs, without a database, with queuetest.Isolate.
package queue

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/riverqueue/river"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/queue/internal/seam"
)

// DefaultQueue is the queue of jobs without On.
const DefaultQueue = "default"

// Config configures the queue module, from QUEUE_* variables and
// origo.Section[queue.Config].
type Config struct {
	// Queues maps each queue to the number of its jobs this process runs at once;
	// with 0 it only dispatches to it. Nil is 5 on DefaultQueue. QUEUE_QUEUES,
	// such as "default=5,mail=2".
	Queues map[string]int
	// Attempts is how often a job runs before it is given up, 25 by default (about
	// three weeks). QUEUE_ATTEMPTS. Attempts on a job overrides it.
	Attempts int
	// Timeout cancels the ctx of a job that runs longer, 1 minute by default;
	// NoTimeout disables it. QUEUE_TIMEOUT. Timeout on a job overrides it.
	Timeout time.Duration
	// PollInterval is how often idle workers look for jobs, 1 second by default.
	// QUEUE_POLL_INTERVAL.
	PollInterval time.Duration
	// ShutdownTimeout is how long running jobs may take to finish on shutdown, 30
	// seconds by default. QUEUE_SHUTDOWN_TIMEOUT.
	ShutdownTimeout time.Duration

	// insert, when set, receives the dispatched jobs instead of the database, after
	// the commit of a transaction.
	insert func(ctx context.Context, d Dispatched) error
	envErr error
}

func init() {
	seam.SetInsert = func(cfg, insert any) {
		cfg.(*Config).insert = insert.(func(context.Context, Dispatched) error)
	}
}

// NoTimeout lets jobs run without a time limit.
const NoTimeout time.Duration = -1

// Dispatched describes a dispatched job.
type Dispatched struct {
	// Job is its name and Queue the queue it waits in.
	Job, Queue string
	// Input is the value given to Dispatch.
	Input any
	// At is when it may run at the earliest; zero is now.
	At time.Time
	// Unique is set by Unique and UniqueFor, and Within is the period of UniqueFor.
	Unique bool
	Within time.Duration
}

var module = origo.Register(origo.Module[Config, *state]{
	Name: "queue",
	Default: Config{
		Attempts: 25, Timeout: time.Minute, PollInterval: time.Second, ShutdownTimeout: 30 * time.Second,
	},
	Env: func(c *Config, env *origo.Env) {
		if list := env.List("QUEUES"); list != nil {
			c.Queues, c.envErr = parseQueues(list)
		}
		c.Attempts = env.Int("ATTEMPTS", c.Attempts)
		c.Timeout = env.Duration("TIMEOUT", c.Timeout)
		c.PollInterval = env.Duration("POLL_INTERVAL", c.PollInterval)
		c.ShutdownTimeout = env.Duration("SHUTDOWN_TIMEOUT", c.ShutdownTimeout)
	},
	Validate: validate,
	Start: func(c Config) (*state, error) {
		if err := validate(c); err != nil {
			return nil, err
		}
		if c.Queues == nil {
			c.Queues = map[string]int{DefaultQueue: 5}
		}
		c.Queues = maps.Clone(c.Queues)
		return &state{cfg: c}, nil
	},
	Describe: func(st *state) string {
		if st.jobs == nil {
			return "no queue channel"
		}
		parts := make([]string, 0, len(st.cfg.Queues))
		for _, q := range slices.Sorted(maps.Keys(st.cfg.Queues)) {
			parts = append(parts, q+"="+strconv.Itoa(st.cfg.Queues[q]))
		}
		return "river, workers " + strings.Join(parts, ", ")
	},
})

func parseQueues(list []string) (map[string]int, error) {
	queues := make(map[string]int, len(list))
	for _, item := range list {
		name, n, _ := strings.Cut(item, "=")
		workers, err := strconv.Atoi(strings.TrimSpace(n))
		if err != nil {
			return nil, errors.New(`QUEUES must list queues with their workers, such as "default=5,mail=2"`)
		}
		name = strings.TrimSpace(name)
		if _, dup := queues[name]; dup {
			return nil, errors.New("QUEUES names a queue twice")
		}
		queues[name] = workers
	}
	return queues, nil
}

func validate(c Config) error {
	var errs []error
	if c.Queues == nil { // else Configure replaced QUEUE_QUEUES
		errs = append(errs, c.envErr)
	}
	if c.Queues != nil && len(c.Queues) == 0 {
		errs = append(errs, errors.New("no queue in Queues: name at least one, with 0 workers to only dispatch"))
	}
	for name, n := range c.Queues {
		if !validQueue(name) {
			errs = append(errs, errors.New("a queue name must be lower case letters and digits, with single - or _ between them, at most 64 bytes"))
		}
		if n < 0 || n > 10_000 {
			errs = append(errs, errors.New("the workers of a queue must be between 0 and 10000"))
		}
	}
	if c.Attempts < 1 || c.Attempts > maxAttempts {
		errs = append(errs, fmt.Errorf("Attempts must be between 1 and %d", maxAttempts))
	}
	if c.Timeout <= 0 && c.Timeout != NoTimeout {
		errs = append(errs, errors.New("Timeout must be positive, or NoTimeout"))
	}
	if c.PollInterval < 100*time.Millisecond {
		errs = append(errs, errors.New("PollInterval must be at least 100ms"))
	}
	if c.ShutdownTimeout <= 0 {
		errs = append(errs, errors.New("ShutdownTimeout must be positive"))
	}
	return errors.Join(errs...)
}

// maxAttempts is the limit of River's smallint column.
const maxAttempts = 32767

func validQueue(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	sep := true // no separator at the start, at the end, or after another
	for _, c := range []byte(s) {
		isSep := c == '-' || c == '_'
		if isSep && sep || !isSep && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
		sep = isSep
	}
	return !sep
}

type (
	onKey       struct{}
	attemptsKey struct{}
	timeoutKey  struct{}
	priorityKey struct{}
)

// On puts the job, or the jobs of a branch, in the named queue of Config.Queues
// instead of DefaultQueue: a.Queue("emails.welcome", queue.On("mail")).
func On(name string) core.QueueOption { return core.NewQueueOption(channel.Key{}, onKey{}, name) }

// Attempts overrides Config.Attempts for a job or a branch of jobs. With 1 it is never
// retried after an error.
func Attempts(n int) core.QueueOption {
	return core.NewQueueOption(channel.Key{}, attemptsKey{}, n)
}

// Timeout overrides Config.Timeout for a job or a branch of jobs.
func Timeout(d time.Duration) core.QueueOption {
	return core.NewQueueOption(channel.Key{}, timeoutKey{}, d)
}

// Priority orders the waiting jobs of a queue, from 1 (first, the default) to 4.
func Priority(n int) core.QueueOption {
	return core.NewQueueOption(channel.Key{}, priorityKey{}, n)
}

// Option changes one Dispatch.
type Option struct {
	apply func(context.Context, *Dispatched)
}

// Delay runs the job after d at the earliest, counted from core.Now. Workers compare
// with the real time, so under a frozen clock check the time in queuetest instead.
func Delay(d time.Duration) Option {
	return Option{func(ctx context.Context, x *Dispatched) { x.At = core.Now(ctx).Add(d) }}
}

// At runs the job at t at the earliest.
func At(t time.Time) Option {
	return Option{func(_ context.Context, x *Dispatched) { x.At = t }}
}

// Unique drops the job when one with the same name and input is still waiting,
// running or to be retried.
func Unique() Option {
	return Option{func(_ context.Context, x *Dispatched) { x.Unique, x.Within = true, 0 }}
}

// UniqueFor drops the job when one with the same name and input, completed ones included
// but not those given up, is to run in the same period: time is split in periods of d,
// from 1 second to 24 hours, so two dispatches around a boundary both run.
func UniqueFor(d time.Duration) Option {
	if d == 0 {
		d = -1 // refused, not Unique
	}
	return Option{func(_ context.Context, x *Dispatched) { x.Unique, x.Within = true, d }}
}

// Discard returns an error that gives up the job at once, whatever attempts it has left:
// return it from a job's command when err can't be fixed by a retry. queue:failed lists
// the job.
func Discard(err error) error {
	if err == nil {
		err = errors.New("discarded")
	}
	return river.JobCancel(err)
}

// Snooze returns an error that runs the job again after d, without using up an attempt
// and without logging a failure: return it from a job's command when it is too early to
// work. A db.Transaction it passes through rolls back.
func Snooze(d time.Duration) error { return river.JobSnooze(max(d, 0)) }

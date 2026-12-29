// Package queue runs origo commands as background jobs, stored by River
// (https://riverqueue.com) in the app's origo/database, on PostgreSQL or SQLite, or in a
// server of their own by a driver such as origo/queue/redis.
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
//	a.QUEUE("emails.welcome", queue.Attempts(5)).Command(emails.SendWelcome)
//
//	// any command
//	err := emails.Welcome.Dispatch(ctx, emails.WelcomeInput{UserID: id}, queue.Delay(time.Minute))
//
// Dispatch checks the input's validation rules, so a bad one fails the caller and never
// reaches a worker. Inside db.Transaction the job joins the transaction: a rollback drops
// it, and no worker sees it before the commit. The worker runs the command through its
// queue view: Before hooks, middleware (With and WithQUEUE), resolvers and validation. An
// InTransform or Validate method runs only there. The input is stored as plain JSON:
// dispatch the ID of a record, never a secret.
//
// # Drivers
//
// QUEUE_DRIVER says what Dispatch does with a job. Without it, it is database when the app
// has a default database, else sync:
//
//   - database stores it for a worker, with everything below. A local app needs no server:
//     DATABASE_URL=sqlite://storage/app.db, and production changes only the URL.
//   - sync runs it inside Dispatch, or after the commit in a transaction, where its error is
//     logged as that of db.AfterCommit. It runs once, as on a worker, and Dispatch returns
//     its error. Delay, At, Unique and Debounce are ignored and nothing is stored, so
//     the commands of Queue find no job. Chains, batches, OnFailure and Processed work, and a
//     job that asks to run again, as with Snooze, has failed. So has one dispatched by
//     10,000 others that each dispatched the next, since it would never end.
//   - discard checks the input and drops the job.
//   - any other name is that of a Driver in Config.Drivers, which stores jobs at QUEUE_URL,
//     such as origo/queue/redis.
//
// In production set QUEUE_DRIVER=database, so that an app without its DATABASE_URL fails to
// start instead of running each job in the request that dispatches it. deploy:check warns
// about sync and discard, about an empty driver, since it can't tell whether there is a
// database, and about a Driver without QUEUE_PREFIX. An app that falls back to sync also logs
// a warning as it starts to serve.
//
// SQLite is for one machine: a second process, such as one with queue:work, must open the
// same file, on a local disk. One process writes at a time, so a job that stays long in a
// db.Transaction holds up every dispatch and worker, which fail after the busy_timeout of
// the URL. River's driver for SQLite is also younger than the one for PostgreSQL: prefer
// PostgreSQL in production.
//
// # Jobs outside the database
//
// The jobs of a Driver live in another server, so they can't join a transaction of
// origo/database. Dispatch inside one sends the job after the commit. A rollback still
// drops it, but the job is lost if the process dies in between, and an error of the server
// goes to AfterCommitError of origo/database instead of the caller. Keep
// QUEUE_DRIVER=database for work that the data must not go without, such as a payment.
//
// The rest is the same, but for this:
//
//   - there is no Batch: its Dispatch fails;
//   - a worker holds a job for a minute at a time and renews that while it runs, so the
//     jobs of one that died run again within about a minute, not after an hour as with
//     River. That uses up an attempt;
//   - a worker that can't reach the server when a job ends tries for 30 seconds. After that
//     the job counts as one whose worker died, although it ran;
//   - a job that no command is bound to goes back for 10 seconds, for the worker of a newer
//     release, without using up an attempt;
//   - Migrate is not needed.
//
// Give each app and each environment, such as production and staging, a QUEUE_PREFIX of its
// own when they share the server. Without one, a worker runs the jobs of the others.
//
// Jobs do not move when QUEUE_DRIVER or QUEUE_PREFIX changes. Run those left behind with the
// old value: QUEUE_DRIVER=database app queue:work --stop-when-empty, or the old QUEUE_PREFIX,
// which may be empty.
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
// QUEUE_QUEUES names them with the jobs each runs at once: "default=5,mail=2". A queue
// with 0 is only dispatched to, for another process to work: serve HTTP with
// QUEUE_QUEUES=default=0 and run workers apart, with the queue:work command that Queue
// adds. Every queue a job uses must be named,
// so that none is forgotten. Workers and jobs share the pool of origo/database: keep
// DATABASE_MAX_CONNECTIONS above the number of jobs that run at once, or jobs that need a
// second connection inside a transaction can wait for each other. On shutdown running
// jobs get QUEUE_SHUTDOWN_TIMEOUT to finish before their context is canceled.
//
// With the database driver a worker only takes the jobs whose names its app binds, so one
// of a newer release waits for a worker that has it, without using up an attempt. River's
// rescuer is the exception: the worker it elects as leader frees the stuck jobs of every
// queue, and gives up those whose names it does not bind, without OnFailure, Processed or
// batch counting. So finish a rollout soon, and don't let apps with different jobs share the
// tables. With any driver, a chain also needs its next job bound where the one before it
// runs.
//
// # Failures
//
// A job runs at least once: make it idempotent, since a worker that dies after its
// side effects leaves the job to be run again, and so does a batch job that could not be
// counted as given up, after a few seconds. A failed job is retried with a growing
// delay until it used up its Attempts. An error of category invalid is final, since
// the same input fails again, as is one from Discard or with a method Permanent() bool
// that returns true, such as that of origo/mail for a refused recipient.
//
// Snooze runs the job later without using up an attempt. So does an error that says how
// long to wait: one of category limited with a Retry-After header, such as that of
// cache.Throttle, or one with a method RetryAfter() time.Duration that returns more than
// zero, such as that of origo/mail for the rate limit of a provider, which is also logged
// as a warning. Nothing limits how often a job waits so, and the event Processed reports
// each time as Snoozed.
//
// OnFailure runs when a job is given up.
//
// An attempt that runs again only logs a warning. The error that ends the job is logged
// and reported, as origo.Config.Errors says, unless the job declares it. With the default of
// 25 Attempts that is after about three weeks, so QUEUE_REPORT_FIRST_FAILURE=true reports the
// error of the first attempt too. The text of an error is stored
// with the job: the queue:failed and queue:retry commands of Queue list and rerun what is
// left. Failed jobs are kept until queue:flush deletes them: run it with --older from a
// cron job.
//
// # Events, chains and batches
//
// The listener a.QUEUE("orders.invoice", queue.When(orders.Paid)).Command(f) runs
// as a job queued in the transaction that dispatches the event; one that fails on sync does
// not stop the other listeners. Chain runs jobs one after
// another, and Batch runs them together and then others. A job of a batch that
// queue:clear, queue:forget or queue:flush deletes counts as given up.
//
// # Jobs of other modules
//
// A module such as origo/mail binds a job of its own, "mail.deliver" for a mailable with
// ShouldQueue, when
// the app has this channel. It waits in DefaultQueue, in the queue that the module's
// configuration names, or, when Config.Queues has no DefaultQueue, in the first of its
// queues by name. Processes with different QUEUE_QUEUES can so choose different queues, and
// the job then waits for a worker of the other one: name the queue in all of them, such as
// with MAIL_QUEUE.
//
// Tests record the dispatched jobs, without a database, with queuetest.Isolate.
package queue

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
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
	// Driver is where jobs go: "database", "sync" or "discard", as the package says, or
	// the name of one of Drivers. Empty is database when origo/database has a default
	// connection, else sync. QUEUE_DRIVER.
	Driver string
	// Drivers are the drivers Driver may name besides the built-in ones.
	// Importing the package of one adds it. Append one of the app's own, which
	// replaces an imported one with its name.
	Drivers []Driver
	// URL is the address of one of Drivers, such as redis://localhost:6379/0. QUEUE_URL.
	URL string
	// Prefix keeps apps and environments that share the server of one of Drivers apart:
	// without it they run each other's jobs, and workers and deploy:check warn.
	// QUEUE_PREFIX, such as "myapp:production:".
	Prefix string
	// Store replaces Driver with a store of your own. Whoever sets it closes it.
	Store Store
	// Queues maps each queue to the number of its jobs this process runs at once;
	// with 0 it only dispatches to it. Nil is 5 on DefaultQueue. QUEUE_QUEUES,
	// such as "default=5,mail=2".
	Queues map[string]int
	// Attempts is how often a job runs before it is given up, 25 by default (about
	// three weeks). QUEUE_ATTEMPTS. Attempts on a job overrides it.
	Attempts int
	// ReportFirstFailure also reports the error of the first attempt of a job that runs again,
	// not only the one that ends it. QUEUE_REPORT_FIRST_FAILURE.
	ReportFirstFailure bool
	// Timeout cancels the ctx of a job that runs longer, 1 minute by default;
	// NoTimeout disables it. QUEUE_TIMEOUT. Timeout on a job overrides it.
	Timeout time.Duration
	// PollInterval is how often idle workers look for jobs, 1 second by default. On
	// SQLite a new job also wakes them. QUEUE_POLL_INTERVAL.
	PollInterval time.Duration
	// ShutdownTimeout is how long running jobs may take to finish on shutdown, 30
	// seconds by default. QUEUE_SHUTDOWN_TIMEOUT.
	ShutdownTimeout time.Duration

	fake   *seam.Fake
	envErr error
}

func init() { seam.Set = func(cfg any, f *seam.Fake) { cfg.(*Config).fake = f } }

// NoTimeout lets jobs run without a time limit.
const NoTimeout time.Duration = -1

var module = origo.Register(origo.Module[Config, *state]{
	Name: "queue",
	Default: Config{
		Attempts: 25, Timeout: time.Minute, PollInterval: time.Second, ShutdownTimeout: 30 * time.Second,
	},
	Env: func(c *Config, env *origo.Env) {
		if list := env.List("QUEUES"); list != nil {
			c.Queues, c.envErr = parseQueues(list)
		}
		c.Driver = env.String("DRIVER", c.Driver)
		c.URL = env.String("URL", c.URL)
		c.Prefix = env.String("PREFIX", c.Prefix)
		c.Attempts = env.Int("ATTEMPTS", c.Attempts)
		c.ReportFirstFailure = env.Bool("REPORT_FIRST_FAILURE", c.ReportFirstFailure)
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
		return newState(c)
	},
	Stop: func(_ context.Context, st *state) error {
		if st.closer == nil {
			return nil
		}
		return st.closer.Close()
	},
	Deploy: func(c Config) []string {
		if c.Store != nil {
			return nil
		}
		switch c.Driver {
		case "":
			if c.URL != "" {
				return []string{"QUEUE_URL is set but QUEUE_DRIVER is not, so jobs do not go there"}
			}
			return []string{"QUEUE_DRIVER is not set: without a database, jobs run inside the request that dispatches them, once: set it to database"}
		case driverSync:
			return []string{"QUEUE_DRIVER is sync: jobs run inside the request that dispatches them, once: use database"}
		case driverDiscard:
			return []string{"QUEUE_DRIVER is discard: no job ever runs: use database"}
		case driverDatabase:
		default:
			if c.Prefix == "" {
				return []string{noPrefix}
			}
		}
		return nil
	},
	Describe: describe,
})

const noPrefix = "QUEUE_PREFIX is not set: apps and environments that share the server of QUEUE_URL run each other's jobs: set one for each, such as myapp:production:"

func describe(st *state) string {
	if st.jobs == nil {
		return "no queue channel"
	}
	if _, ok := st.engine.(*inline); ok {
		return st.about
	}
	parts := make([]string, 0, len(st.cfg.Queues))
	for _, q := range slices.Sorted(maps.Keys(st.cfg.Queues)) {
		parts = append(parts, q+"="+strconv.Itoa(st.cfg.Queues[q]))
	}
	return st.about + ", workers " + strings.Join(parts, ", ")
}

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
	d, err := c.driver()
	if err == nil && d != nil && d.Validate != nil {
		if err = d.Validate(c.URL); err != nil {
			err = fmt.Errorf("QUEUE_URL: %w", err)
		}
	}
	errs = append(errs, err)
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
	backoffKey  struct{}
	failureKey  struct{}
)

// JobOption configures a job, such as Attempts(3). Pass it to QUEUE.
type JobOption core.ChannelOption

func jobOption(key, value any) JobOption {
	return JobOption(core.NewChannelOption(channel.Key{}, key, value))
}

// On puts the job, or the jobs of a branch, in the named queue of Config.Queues
// instead of DefaultQueue: a.QUEUE("emails.welcome", queue.On("mail")).
func On(name string) JobOption { return jobOption(onKey{}, name) }

// When also queues the job each time event is dispatched, in the transaction that dispatches
// it, with the payload as its input:
//
//	a.QUEUE("orders.invoice", queue.When(orders.Paid)).Command(orders.SendInvoice)
//
// Repeat it for a job with more than one event. ON is for a listener that runs at once.
func When(event core.EventSpec) JobOption {
	return JobOption(core.NewListenOption(channel.Key{}, event))
}

// Attempts overrides Config.Attempts for a job or a branch of jobs. With 1 it is never
// retried after an error.
func Attempts(n int) JobOption {
	return jobOption(attemptsKey{}, n)
}

// Timeout overrides Config.Timeout for a job or a branch of jobs.
func Timeout(d time.Duration) JobOption {
	return jobOption(timeoutKey{}, d)
}

// Priority orders the waiting jobs of a queue, from 1 (first, the default) to 4.
func Priority(n int) JobOption {
	return jobOption(priorityKey{}, n)
}

// Backoff sets how long a job, or each job of a branch, waits before each retry: the
// last duration repeats. Without it the wait grows with the fourth power of the number
// of errors, from a second to about three weeks in all for 25 attempts.
func Backoff(waits ...time.Duration) JobOption {
	return jobOption(backoffKey{}, waits)
}

type failureHook struct {
	in  reflect.Type
	run func(ctx context.Context, in any, err error) error
}

// OnFailure calls f when a job is given up: after its last attempt, invalid input or
// Discard. T is the input of the command, or any for a branch of different jobs; the
// fields resolvers fill are zero. An error of f is logged. With the database driver f is
// not called for a job whose worker died during the last attempt, and can run twice if the
// worker dies right after it. With one of Config.Drivers it is called for the first, but
// not when the worker dies between storing the failure and calling it.
func OnFailure[T any](f func(ctx context.Context, in T, err error) error) JobOption {
	return jobOption(failureKey{}, &failureHook{reflect.TypeFor[T](), func(ctx context.Context, in any, err error) error {
		return f(ctx, in.(T), err)
	}})
}

// Attempt is the current run of a job.
type Attempt struct {
	// ID is the job's ID, as queue:failed shows it, or a random one with QUEUE_DRIVER=sync.
	ID    int64  `json:"id"`
	Job   string `json:"job"`
	Queue string `json:"queue"`
	// Number counts the attempts from 1, without snoozes, and Max is the last one.
	Number int `json:"number"`
	Max    int `json:"max"`
}

type attemptKey struct{}

// AttemptOf returns the run ctx belongs to, and false outside a job.
func AttemptOf(ctx context.Context) (Attempt, bool) {
	a, ok := ctx.Value(attemptKey{}).(Attempt)
	return a, ok
}

// Outcome is how an attempt ended.
type Outcome string

// Outcomes of an attempt.
const (
	Succeeded Outcome = "succeeded"
	Snoozed   Outcome = "snoozed"  // runs later without using up an attempt
	Retrying  Outcome = "retrying" // failed, to be retried
	Failed    Outcome = "failed"   // given up
	Skipped   Outcome = "skipped"  // its batch was canceled
)

// Result describes a finished attempt.
type Result struct {
	Attempt  Attempt       `json:"attempt"`
	Outcome  Outcome       `json:"outcome"`
	Duration time.Duration `json:"duration"`
	// Error is the text of the error, for Retrying and Failed.
	Error string `json:"error,omitzero"`
}

// Processed is the event workers dispatch after each attempt, for metrics and alerts:
// a.ON(queue.Processed).Command(ops.RecordJob). Its listeners run on the worker.
var Processed = core.Event[Result]("queue.processed")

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

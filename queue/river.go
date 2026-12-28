package queue

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/riverdriver/riversqlite"
	"github.com/riverqueue/river/rivermigrate"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/commit"
)

// stored is the engine of the database driver: River's tables on PostgreSQL or SQLite.
type stored struct {
	st *state

	mu     sync.Mutex
	client *river.Client[*sql.Tx]
	pool   *sql.DB // of client
}

// payload is the River args of every job: its name and the stored JSON.
type payload struct {
	name string
	data []byte
}

func (p payload) Kind() string                 { return p.name }
func (p payload) MarshalJSON() ([]byte, error) { return p.data, nil }

// database returns the app's database on its default connection.
func database(ctx context.Context) (commit.SQL, error) {
	return commit.AcquireSQL(db.Connection(ctx, ""))
}

// driver returns the River driver of the dialect. Both take a *sql.Tx.
func driver(c commit.SQL) riverdriver.Driver[*sql.Tx] {
	if c.Postgres {
		return riverdatabasesql.New(c.Pool)
	}
	return riversqlite.New(c.Pool)
}

// logger passes River only its warnings: Work logs failed jobs.
func logger() *slog.Logger { return slog.New(warnings{slog.Default().Handler()}) }

// river returns the client that stores and reads jobs, made at the first use since
// the database may not be configured in commands that never touch the queue. It never
// works jobs: a River client races when it inserts while it starts.
func (e *stored) river(c commit.SQL) (*river.Client[*sql.Tx], error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	// A migration without a transaction runs on a pool of its own.
	if e.client == nil || e.pool != c.Pool {
		cfg := &river.Config{Logger: logger()}
		if !c.Postgres {
			// Of the jobs inserted within a cooldown only the first wakes the workers, which
			// would find the others at their next poll.
			cfg.FetchCooldown = river.FetchCooldownMin
		}
		client, err := river.NewClient(driver(c), cfg)
		if err != nil {
			return nil, fmt.Errorf("queue: %w", err)
		}
		e.client, e.pool = client, c.Pool
	}
	return e.client, nil
}

// workers returns a client that works queues, and calls done after each attempt.
func (e *stored) workers(c commit.SQL, queues map[string]int, done func()) (*river.Client[*sql.Tx], error) {
	st := e.st
	cfg := &river.Config{
		// A job that only a newer release binds waits for its workers.
		FetchOnlyKnownKinds: true,
		FetchPollInterval:   st.cfg.PollInterval,
		JobTimeout:          st.cfg.Timeout,
		Logger:              logger(),
		Queues:              map[string]river.QueueConfig{},
		SoftStopTimeout:     st.cfg.ShutdownTimeout,
		// UniqueFor reaches as far back as completed jobs are kept.
		CompletedJobRetentionPeriod: retention,
		// Never delete failed jobs: queue:failed and queue:retry need them.
		CancelledJobRetentionPeriod: -1,
		DiscardedJobRetentionPeriod: -1,
		Workers:                     river.NewWorkers(),
	}
	if !c.Postgres {
		cfg.FetchCooldown = 10 * time.Millisecond // a tenth of the default, as the file is local
	}
	// River takes a job for abandoned after RescueStuckJobsAfter, which must exceed
	// the longest one.
	longest, unlimited := st.cfg.Timeout, st.cfg.Timeout == NoTimeout
	for _, j := range st.jobs {
		longest = max(longest, j.timeout)
		unlimited = unlimited || j.timeout == NoTimeout
		if st.faked(j.name) {
			continue
		}
		river.AddWorkerArgs(cfg.Workers, payload{name: j.name}, &worker{e: e, st: st, job: j, done: done})
	}
	cfg.RescueStuckJobsAfter = longest + time.Hour
	if unlimited {
		// ponytail: a job without a limit that runs over a day starts a second time;
		// make this a setting if someone needs longer ones.
		cfg.RescueStuckJobsAfter = max(cfg.RescueStuckJobsAfter, 24*time.Hour)
	}
	for name, n := range queues {
		if n > 0 {
			cfg.Queues[name] = river.QueueConfig{MaxWorkers: n}
		}
	}
	client, err := river.NewClient(driver(c), cfg)
	if err != nil {
		return nil, fmt.Errorf("queue: %w", err)
	}
	return client, nil
}

// fail maps an error of the database, and names the likely cause of a missing table.
func fail(ctx context.Context, c commit.SQL, err error) error {
	missing := strings.Contains(err.Error(), "no such table") // SQLite has no code for it
	err = c.Fail(ctx, err)
	if e, ok := errors.AsType[*db.Error](err); ok && (missing || e.SQLState == "42P01") {
		return fmt.Errorf("queue: the tables are missing: call queue.Migrate in a new migration: %w", err)
	}
	return fmt.Errorf("queue: %w", err)
}

// workOptions are those of queue:work.
type workOptions struct {
	queues        map[string]int // nil for Config.Queues
	stopWhenEmpty bool
	maxJobs       int
	maxTime       time.Duration
}

// running is how many jobs run at once.
func running(queues map[string]int) int {
	n := 0
	for _, workers := range queues {
		n += workers
	}
	return n
}

// kinds returns the names of the jobs this process works, those no test records.
func (st *state) kinds() []string {
	return slices.DeleteFunc(slices.Collect(maps.Keys(st.jobs)), st.faked)
}

// busy reports whether this process has jobs to work in queues.
func (st *state) busy(queues map[string]int) bool { return running(queues) > 0 && len(st.kinds()) > 0 }

// begin returns the context of the workers, which o can end before ctx, the function that
// ends it, and what they call after each attempt.
func (st *state) begin(ctx context.Context, o workOptions) (_ context.Context, stop context.CancelFunc, done func()) {
	ctx, stop = context.WithCancel(st.built.AppContext(channel.Key{}, ctx))
	if o.maxTime > 0 {
		timer := time.AfterFunc(o.maxTime, stop)
		context.AfterFunc(ctx, func() { timer.Stop() })
	}
	var jobs atomic.Int64
	return ctx, stop, func() {
		if n := jobs.Add(1); o.maxJobs > 0 && n >= int64(o.maxJobs) {
			stop()
		}
	}
}

// work runs the jobs of the queues with workers until ctx is canceled or o says so.
func (e *stored) work(ctx context.Context, o workOptions) error {
	st := e.st
	if o.queues == nil {
		o.queues = st.cfg.Queues
	}
	if !st.busy(o.queues) {
		<-ctx.Done()
		return nil
	}
	ctx, stop, done := st.begin(ctx, o)
	defer stop()
	c, err := database(ctx)
	if err != nil {
		return err
	}
	defer c.Release()
	if n, limit := running(o.queues), c.Pool.Stats().MaxOpenConnections; limit > 0 && n >= limit {
		slog.WarnContext(ctx, "queue: jobs can take every database connection and wait for each other: raise DATABASE_MAX_CONNECTIONS above the workers of QUEUE_QUEUES", "workers", n, "connections", limit)
	}
	client, err := e.workers(c, o.queues, done)
	if err != nil {
		return err
	}
	// Workers only log a missing table, forever: fail at once instead.
	if _, err := client.JobList(ctx, river.NewJobListParams().First(1)); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fail(ctx, c, err)
	}
	if err := client.Start(ctx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fail(ctx, c, err)
	}
	if o.stopWhenEmpty {
		worked := slices.DeleteFunc(slices.Collect(maps.Keys(o.queues)), func(q string) bool { return o.queues[q] == 0 })
		names, err := channel.MarshalJSON(worked)
		if err != nil {
			return fmt.Errorf("queue: %w", err)
		}
		kinds, err := channel.MarshalJSON(st.kinds())
		if err != nil {
			return fmt.Errorf("queue: %w", err)
		}
		go stopWhenEmpty(ctx, stop, st.cfg.PollInterval, func() (busy bool, err error) {
			if err = c.Pool.QueryRowContext(ctx, anyLeft.of(c), string(names), string(kinds)).Scan(&busy); err != nil {
				err = c.Fail(ctx, err)
			}
			return busy, err
		})
	}
	<-client.Stopped()
	if ctx.Err() == nil {
		return errors.New("queue: the workers stopped")
	}
	return nil
}

var anyLeft = query{
	postgres: `SELECT EXISTS (SELECT 1 FROM river_job WHERE queue IN (SELECT jsonb_array_elements_text($1::jsonb))
		AND kind IN (SELECT jsonb_array_elements_text($2::jsonb))
		AND (state = 'running' OR (state = 'available' OR state IN ('scheduled', 'retryable') AND scheduled_at <= now())
			AND queue NOT IN (SELECT name FROM river_queue WHERE paused_at IS NOT NULL)))`,
	sqlite: `SELECT EXISTS (SELECT 1 FROM river_job WHERE queue IN (SELECT value FROM json_each($1))
		AND kind IN (SELECT value FROM json_each($2))
		AND (state = 'running' OR (state = 'available' OR state IN ('scheduled', 'retryable') AND scheduled_at <= datetime('now', 'subsec'))
			AND queue NOT IN (SELECT name FROM river_queue WHERE paused_at IS NOT NULL)))`,
}

// stopWhenEmpty calls stop once busy reports that no job of the worker runs or is ready to.
// The waiting jobs of a paused queue are not ready.
func stopWhenEmpty(ctx context.Context, stop func(), every time.Duration, busy func() (bool, error)) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		switch left, err := busy(); {
		case err != nil:
			slog.WarnContext(ctx, "queue: count the jobs left", "error", err)
		case !left:
			stop()
		}
	}
}

// settleRetry is how long a job waits to run again when its batch could not count it.
const settleRetry = 5 * time.Second

// worker runs one command for River.
type worker struct {
	river.WorkerDefaults[payload]
	e    *stored
	st   *state
	job  *job
	done func()
}

// Timeout returns the time limit of the job.
func (w *worker) Timeout(*river.Job[payload]) time.Duration { return w.job.timeout }

// NextRetry follows Backoff, or River's schedule when it returns zero.
func (w *worker) NextRetry(rj *river.Job[payload]) time.Time {
	waits := w.job.backoff
	if len(waits) == 0 {
		return time.Time{}
	}
	return time.Now().Add(waits[min(len(rj.Errors), len(waits)-1)])
}

// Work runs the command, then what depends on its outcome.
func (w *worker) Work(ctx context.Context, rj *river.Job[payload]) error {
	defer w.done()
	at := Attempt{ID: rj.ID, Job: w.job.name, Queue: rj.Queue, Number: rj.Attempt, Max: rj.MaxAttempts}
	start := time.Now()
	var m metadata
	outcome, wait, err := Retrying, time.Duration(0), channel.UnmarshalJSON(rj.Metadata, &m)
	next := m.Origo
	// What to report err with, or nil when the job declares it.
	unexpected := context.WithValue(ctx, attemptKey{}, at)
	if err == nil && len(next.Chain) > 0 {
		// Before the job runs: a worker of an older release may not have the next one.
		_, err = w.st.follow(next.Chain, "")
	}
	canceled := false
	if err == nil && next.Batch != "" {
		canceled, err = w.e.canceled(ctx, next.Batch)
	}
	if canceled {
		outcome = Skipped
	} else if err == nil {
		outcome, wait, unexpected, err = w.st.attempt(ctx, w.job, rj.Args.data, at)
	}

	// The time limit of the job does not cut what follows it.
	after, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if (outcome == Succeeded || outcome == Skipped) && (next.Batch != "" || len(next.Chain) > 0) {
		if cerr := w.e.complete(after, rj, next, canceled); cerr != nil {
			// River discards a final attempt on a plain error, even if a newer
			// attempt owns the row. A snooze keeps the job available for recovery.
			if errors.Is(cerr, errStale) {
				outcome, wait, err = Snoozed, settleRetry, cerr
			} else {
				outcome, err = Retrying, fmt.Errorf("queue: the job ran, but what follows it was not queued: %w", cerr)
			}
		}
	}
	if outcome == Retrying && at.Number >= at.Max {
		outcome = Failed
	}
	// Before the job is given up for good: one that is not counted would leave its batch
	// unfinished, so it runs again instead.
	if outcome == Failed && next.Batch != "" {
		switch berr := w.e.giveUp(after, rj, next.Batch); {
		case errors.Is(berr, errStale):
			outcome, wait, err = Snoozed, settleRetry, berr
		case berr != nil:
			slog.ErrorContext(ctx, "queue: count a failed job of a batch, which runs again", "batch", next.Batch, "id", at.ID, "error", berr, "cause", err)
			outcome, wait = Snoozed, settleRetry
		}
	}
	w.st.logFailure(ctx, unexpected, w.job, at, outcome, err)
	logPutOff(ctx, at, outcome, wait, err)
	w.st.ended(after, w.job, rj.Args.data, at, outcome, time.Since(start), err)
	switch outcome {
	case Succeeded, Skipped:
		return nil
	case Snoozed:
		return river.JobSnooze(wait)
	case Failed:
		return river.JobCancel(err)
	}
	return err
}

// logFailure logs the error of an attempt: a warning when the job runs again. An error that
// ends the job, or the first one with ReportFirstFailure, is reported with the ctx unexpected
// unless the job declares it.
func (st *state) logFailure(ctx, unexpected context.Context, j *job, at Attempt, o Outcome, err error) {
	if err == nil || o != Retrying && o != Failed {
		return
	}
	attrs := []any{"job", at.Job, "id", at.ID, "attempt", at.Number, "of", at.Max}
	if unexpected != nil {
		// The job may have used up its time, which must not cut the report.
		unexpected = context.WithoutCancel(unexpected)
	}
	switch {
	case o == Failed && unexpected != nil:
		j.cmd.ReportFailure(channel.Key{}, unexpected, "queue", "queue: job failed", err, attrs...)
	case o == Failed:
		slog.ErrorContext(ctx, "queue: job failed", append(attrs, "error", err)...)
	case at.Number == 1 && st.cfg.ReportFirstFailure && unexpected != nil:
		j.cmd.ReportFailure(channel.Key{}, unexpected, "queue", "queue: job failed and will be retried", err, attrs...)
	default:
		if p, ok := errors.AsType[*core.PanicError](err); ok {
			attrs = append(attrs, "stack", p.Stack)
		}
		slog.WarnContext(ctx, "queue: job failed and will be retried", append(attrs, "error", err)...)
	}
}

// logPutOff warns about a job that waits because a provider refused it, maybe for days: no
// command or event shows that with its reason.
func logPutOff(ctx context.Context, at Attempt, o Outcome, wait time.Duration, err error) {
	if o == Snoozed && retryAfter(err) > 0 {
		slog.WarnContext(ctx, "queue: job put off", "job", at.Job, "id", at.ID, "wait", wait, "error", err)
	}
}

// ended calls OnFailure for a job that is given up, and dispatches Processed.
func (st *state) ended(ctx context.Context, j *job, data []byte, at Attempt, o Outcome, took time.Duration, err error) {
	if o == Failed {
		j.failed(ctx, data, at, err)
	}
	result := Result{Attempt: at, Outcome: o, Duration: took}
	if err != nil && o != Snoozed {
		result.Error = err.Error()
	}
	if err := Processed.Dispatch(ctx, result); err != nil {
		slog.ErrorContext(ctx, "queue: a listener of queue.Processed failed", "job", at.Job, "id", at.ID, "error", err)
	}
}

// failed calls OnFailure.
func (j *job) failed(ctx context.Context, data []byte, at Attempt, cause error) {
	if j.failure == nil {
		return
	}
	defer func() {
		if p := recover(); p != nil {
			slog.ErrorContext(ctx, "queue: panic in OnFailure", "job", at.Job, "id", at.ID, "panic", p, "stack", string(debug.Stack()))
		}
	}()
	in, err := j.cmd.DecodeInput(channel.Key{}, data)
	if err == nil {
		err = j.failure.run(context.WithValue(ctx, attemptKey{}, at), in, cause)
	}
	if err != nil {
		slog.ErrorContext(ctx, "queue: OnFailure failed", "job", at.Job, "id", at.ID, "error", err)
	}
}

// attempt runs a command once through its queue view. wait is that of a snooze. unexpected
// is the ctx to report cause with, or nil when clients of the command would see cause.
func (st *state) attempt(ctx context.Context, j *job, data []byte, at Attempt) (o Outcome, wait time.Duration, unexpected context.Context, cause error) {
	defer func() {
		// Core lets http.ErrAbortHandler through, and the methods of an error can panic.
		if p := recover(); p != nil {
			o, wait, cause = Retrying, 0, core.Recovered(channel.Key{}, p)
		}
		cause = readable(cause)
	}()
	read, checkEmpty := core.JSONRequest(channel.Key{}, data, j.fields)
	var raw error
	unexpected = context.WithValue(ctx, attemptKey{}, at)
	_, err := j.cmd.Run(channel.Key{}, unexpected, "queue", channel.Request{
		Read: read, CheckEmpty: checkEmpty,
		// The public error hides the cause, which operators need in queue:failed. It is
		// reported once it is known whether the job runs again.
		OnError: func(ctx context.Context, err error) { unexpected, raw = ctx, err },
	})
	if err == nil {
		return Succeeded, 0, unexpected, nil
	}
	pub, _ := errors.AsType[*core.Error](err)
	if pub != nil && pub.Base() != core.CategoryInternal {
		unexpected = nil
	}
	err = cmp.Or(raw, err)
	if snooze, ok := errors.AsType[*river.JobSnoozeError](err); ok {
		return Snoozed, snooze.Duration, unexpected, err
	}
	if discard, ok := errors.AsType[*river.JobCancelError](err); ok {
		return Failed, 0, unexpected, cmp.Or(errors.Unwrap(discard), err)
	}
	if permanent(err) || pub != nil && pub.Base() == core.CategoryInvalid {
		return Failed, 0, unexpected, err
	}
	wait = retryAfter(err)
	if wait <= 0 && pub != nil && pub.Base() == core.CategoryLimited {
		wait = retryAfterHeader(pub)
	}
	if wait > 0 {
		return Snoozed, wait, unexpected, err
	}
	return Retrying, 0, unexpected, err
}

// readable returns err, or an error in its place when its Error method panics, as that of
// a nil pointer returned as an error does.
func readable(err error) (out error) {
	defer func() {
		if p := recover(); p != nil {
			out = fmt.Errorf("an error of type %T, whose Error method panics: %v", err, p)
		}
	}()
	if err != nil {
		_ = err.Error()
	}
	return err
}

// permanent reports whether err, or the first error it wraps that can tell, has a
// Permanent method that returns true. Joined errors must all be permanent, since a retry
// may fix the others.
func permanent(err error) bool {
	switch err := err.(type) {
	case interface{ Permanent() bool }:
		return err.Permanent()
	case interface{ Unwrap() error }:
		return permanent(err.Unwrap())
	case interface{ Unwrap() []error }:
		errs := err.Unwrap()
		return len(errs) > 0 && !slices.ContainsFunc(errs, func(err error) bool { return !permanent(err) })
	}
	return false
}

// retryAfter returns what the RetryAfter method of err says, or that of the first error it
// wraps that has one, and 0 without a wait. Of joined errors, those that are not permanent
// must all ask to wait, since a retry may fix the others now: the shortest wait counts.
func retryAfter(err error) time.Duration {
	switch err := err.(type) {
	case interface{ RetryAfter() time.Duration }:
		return max(err.RetryAfter(), 0)
	case interface{ Unwrap() error }:
		return retryAfter(err.Unwrap())
	case interface{ Unwrap() []error }:
		var shortest time.Duration
		for _, err := range err.Unwrap() {
			if permanent(err) {
				continue
			}
			wait := retryAfter(err)
			if wait == 0 {
				return 0
			}
			if shortest == 0 || wait < shortest {
				shortest = wait
			}
		}
		return shortest
	}
	return 0
}

// retryAfterHeader returns the Retry-After header of a failure, which is in seconds.
func retryAfterHeader(e *core.Error) time.Duration {
	for _, f := range e.Headers() {
		if _, name, _ := channel.Tag(f.Tag, "http"); strings.EqualFold(name, "Retry-After") {
			if v := e.Value(f); v.CanInt() {
				return time.Duration(v.Int()) * time.Second
			}
		}
	}
	return 0
}

// fakeAttempt runs a job for queuetest, without storing it.
func (st *state) fakeAttempt(ctx context.Context, name string, in any, number int) (any, int64, error) {
	r, err := st.prepare(Pending{job: name, in: in}, false)
	if err != nil {
		return Failed, 0, err
	}
	at := Attempt{ID: 1, Job: name, Queue: r.d.Queue, Number: number, Max: r.job.attempts}
	o, wait, _, err := st.attempt(st.built.AppContext(channel.Key{}, ctx), r.job, r.data, at)
	if o == Retrying && number >= at.Max {
		o = Failed
	}
	return o, int64(wait), err
}

// warnings hides River's informational messages, which include failed jobs: Work
// logs those as errors.
type warnings struct{ slog.Handler }

func (h warnings) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= slog.LevelWarn && h.Handler.Enabled(ctx, l)
}
func (h warnings) WithAttrs(a []slog.Attr) slog.Handler { return warnings{h.Handler.WithAttrs(a)} }
func (h warnings) WithGroup(n string) slog.Handler      { return warnings{h.Handler.WithGroup(n)} }

// Migrate creates the tables of the queue on PostgreSQL or SQLite, whatever
// QUEUE_DRIVER says, or brings them to the version this release needs. Use it as the Run
// of a migration of origo/database/migrate with NoTransaction: PostgreSQL can't run all
// the steps in one transaction. A failed run continues where it stopped.
func Migrate(ctx context.Context) error {
	c, err := database(ctx)
	if err != nil {
		return err
	}
	defer c.Release()
	if c.Tx != nil {
		return errors.New("queue: Migrate can't run in a transaction: set NoTransaction on its migration")
	}
	m, err := rivermigrate.New(driver(c), &rivermigrate.Config{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		return fmt.Errorf("queue: %w", err)
	}
	if _, err := m.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		return fmt.Errorf("queue: %w", c.Fail(ctx, err))
	}
	if _, err := c.Pool.ExecContext(ctx, batchTable.of(c)); err != nil {
		return fmt.Errorf("queue: %w", c.Fail(ctx, err))
	}
	return nil
}

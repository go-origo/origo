package queue

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/commit"
)

// state is the module state of one app.
type state struct {
	cfg   Config
	jobs  map[string]*job // nil without the channel
	built *core.Built

	mu     sync.Mutex
	client *river.Client[*sql.Tx]
	pool   *sql.DB // of client
}

// payload is the River args of every job: its name and the stored JSON.
type payload struct {
	name string
	data []byte
}

func (p payload) Kind() string                  { return p.name }
func (p payload) MarshalJSON() ([]byte, error)  { return p.data, nil }
func (p *payload) UnmarshalJSON(b []byte) error { p.data = append([]byte(nil), b...); return nil }

// database returns the app's database on its default connection.
func database(ctx context.Context) (commit.SQL, error) {
	c, err := commit.AcquireSQL(db.Connection(ctx, ""))
	if err == nil && !c.Postgres {
		c.Release()
		return commit.SQL{}, fmt.Errorf("queue: %w: it needs PostgreSQL", db.ErrUnsupported)
	}
	return c, err
}

// logger passes River only its warnings: Work logs failed jobs.
func logger() *slog.Logger { return slog.New(warnings{slog.Default().Handler()}) }

// river returns the client that stores and reads jobs, made at the first use since
// the database may not be configured in commands that never touch the queue. It never
// works jobs: a River client races when it inserts while it starts.
func (st *state) river(pool *sql.DB) (*river.Client[*sql.Tx], error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	// A migration without a transaction runs on a pool of its own.
	if st.client == nil || st.pool != pool {
		client, err := river.NewClient(riverdatabasesql.New(pool), &river.Config{Logger: logger()})
		if err != nil {
			return nil, fmt.Errorf("queue: %w", err)
		}
		st.client, st.pool = client, pool
	}
	return st.client, nil
}

// workers returns a client that works the queues.
func (st *state) workers(pool *sql.DB) (*river.Client[*sql.Tx], error) {
	cfg := &river.Config{
		FetchPollInterval: st.cfg.PollInterval,
		JobTimeout:        st.cfg.Timeout,
		Logger:            logger(),
		Queues:            map[string]river.QueueConfig{},
		SoftStopTimeout:   st.cfg.ShutdownTimeout,
		// UniqueFor reaches as far back as completed jobs are kept.
		CompletedJobRetentionPeriod: retention,
		Workers:                     river.NewWorkers(),
	}
	// River takes a job for abandoned after RescueStuckJobsAfter, which must exceed
	// the longest one.
	longest, unlimited := st.cfg.Timeout, st.cfg.Timeout == NoTimeout
	for _, j := range st.jobs {
		longest = max(longest, j.timeout)
		unlimited = unlimited || j.timeout == NoTimeout
		river.AddWorkerArgs(cfg.Workers, payload{name: j.name}, &worker{job: j})
	}
	cfg.RescueStuckJobsAfter = longest + time.Hour
	if unlimited {
		// ponytail: a job without a limit that runs over a day starts a second time;
		// make this a setting if someone needs longer ones.
		cfg.RescueStuckJobsAfter = max(cfg.RescueStuckJobsAfter, 24*time.Hour)
	}
	for name, n := range st.cfg.Queues {
		if n > 0 {
			cfg.Queues[name] = river.QueueConfig{MaxWorkers: n}
		}
	}
	client, err := river.NewClient(riverdatabasesql.New(pool), cfg)
	if err != nil {
		return nil, fmt.Errorf("queue: %w", err)
	}
	return client, nil
}

// retention is how long completed jobs are kept, River's default.
const retention = 24 * time.Hour

var errForeign = errors.New("queue: Dispatch inside a transaction of another connection: jobs live in the default one, so a rollback would not drop the job; use db.Outside(ctx) to queue it anyway")

func (st *state) insert(ctx context.Context, j *job, d Dispatched, data []byte) error {
	if st.cfg.insert != nil {
		// Without a database there is no transaction to check.
		if c, err := commit.AcquireSQL(db.Connection(ctx, "")); err == nil {
			c.Release()
			if c.Foreign {
				return errForeign
			}
		}
		return db.AfterCommit(ctx, func(ctx context.Context) error { return st.cfg.insert(ctx, d) })
	}
	c, err := database(ctx)
	if err != nil {
		return err
	}
	defer c.Release()
	if c.Foreign {
		return errForeign
	}
	client, err := st.river(c.Pool)
	if err != nil {
		return err
	}
	opts := &river.InsertOpts{MaxAttempts: j.attempts, Priority: j.priority, Queue: d.Queue, ScheduledAt: d.At}
	if d.Unique {
		opts.UniqueOpts = river.UniqueOpts{ByArgs: true, ByPeriod: d.Within}
		if d.Within == 0 {
			opts.UniqueOpts.ByState = []rivertype.JobState{
				rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRetryable,
				rivertype.JobStateRunning, rivertype.JobStateScheduled,
			}
		}
	}
	args := payload{j.name, data}
	if c.Tx != nil {
		_, err = client.InsertTx(ctx, c.Tx, args, opts)
	} else {
		_, err = client.Insert(ctx, args, opts)
	}
	if err != nil {
		return hint(c.Fail(ctx, err))
	}
	return nil
}

// hint names the likely cause of a missing table.
func hint(err error) error {
	if e, ok := errors.AsType[*db.Error](err); ok && e.SQLState == "42P01" {
		return fmt.Errorf("queue: the tables are missing: call queue.Migrate in a migration: %w", err)
	}
	return fmt.Errorf("queue: %w", err)
}

// busy reports whether this process has jobs to work.
func (st *state) busy() bool {
	return st.running() > 0 && len(st.jobs) > 0 && st.cfg.insert == nil
}

// running is how many jobs run at once.
func (st *state) running() int {
	n := 0
	for _, workers := range st.cfg.Queues {
		n += workers
	}
	return n
}

// work runs the jobs of the queues with workers until ctx is canceled.
func (st *state) work(ctx context.Context) error {
	if !st.busy() {
		<-ctx.Done()
		return nil
	}
	ctx = st.built.AppContext(channel.Key{}, ctx)
	c, err := database(ctx)
	if err != nil {
		return err
	}
	defer c.Release()
	if n, limit := st.running(), c.Pool.Stats().MaxOpenConnections; limit > 0 && n >= limit {
		slog.WarnContext(ctx, "queue: jobs can take every database connection and wait for each other: raise DATABASE_MAX_CONNECTIONS above the workers of QUEUE_QUEUES", "workers", n, "connections", limit)
	}
	client, err := st.workers(c.Pool)
	if err != nil {
		return err
	}
	// Workers only log a missing table, forever: fail at once instead.
	if _, err := client.JobList(ctx, river.NewJobListParams().First(1)); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return hint(c.Fail(ctx, err))
	}
	if err := client.Start(ctx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return hint(c.Fail(ctx, err))
	}
	<-client.Stopped()
	if ctx.Err() == nil {
		return errors.New("queue: the workers stopped")
	}
	return nil
}

// worker runs one command for River.
type worker struct {
	river.WorkerDefaults[payload]
	job *job
}

// Timeout returns the time limit of the job.
func (w *worker) Timeout(*river.Job[payload]) time.Duration { return w.job.timeout }

// Work runs the command through its queue view.
func (w *worker) Work(ctx context.Context, rj *river.Job[payload]) error {
	read, checkEmpty := core.JSONRequest(channel.Key{}, rj.Args.data, w.job.fields)
	var raw error
	_, err := w.job.cmd.Run(channel.Key{}, ctx, "queue", channel.Request{
		Read: read, CheckEmpty: checkEmpty,
		// The public error hides the cause, which operators need in queue:failed.
		OnRawError: func(err error) { raw = err },
	})
	if err == nil {
		return nil
	}
	pub, ok := errors.AsType[*core.Error](err)
	final := ok && pub.Base() == core.CategoryInvalid
	err = cmp.Or(raw, err)
	if snooze, ok := errors.AsType[*river.JobSnoozeError](err); ok {
		return snooze
	}
	if discard, ok := errors.AsType[*river.JobCancelError](err); ok {
		final, err = true, cmp.Or(errors.Unwrap(discard), err)
	}
	slog.ErrorContext(ctx, "queue: job failed", "job", w.job.name, "id", rj.ID,
		"attempt", rj.Attempt, "of", rj.MaxAttempts, "final", final || rj.Attempt >= rj.MaxAttempts, "error", err)
	if final {
		return river.JobCancel(err)
	}
	return err
}

// warnings hides River's informational messages, which include failed jobs: Work
// logs those as errors.
type warnings struct{ slog.Handler }

func (h warnings) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= slog.LevelWarn && h.Handler.Enabled(ctx, l)
}
func (h warnings) WithAttrs(a []slog.Attr) slog.Handler { return warnings{h.Handler.WithAttrs(a)} }
func (h warnings) WithGroup(n string) slog.Handler      { return warnings{h.Handler.WithGroup(n)} }

// Migrate creates the tables of the queue, or brings them to the version this
// release needs. Use it as the Run of a migration of origo/database/migrate with
// NoTransaction: PostgreSQL can't run all the steps in one transaction. A failed run
// continues where it stopped.
func Migrate(ctx context.Context) error {
	c, err := database(ctx)
	if err != nil {
		return err
	}
	defer c.Release()
	if c.Tx != nil {
		return errors.New("queue: Migrate can't run in a transaction: set NoTransaction on its migration")
	}
	m, err := rivermigrate.New(riverdatabasesql.New(c.Pool), &rivermigrate.Config{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		return fmt.Errorf("queue: %w", err)
	}
	if _, err := m.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		return fmt.Errorf("queue: %w", c.Fail(ctx, err))
	}
	return nil
}

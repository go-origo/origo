package queue

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/internal/commit"
)

type (
	// FailedJob is a job that was given up.
	FailedJob struct {
		ID       int64     `json:"id"`
		Job      string    `json:"job"`
		Queue    string    `json:"queue"`
		Attempts int       `json:"attempts"`
		FailedAt time.Time `json:"failed_at"`
		Error    string    `json:"error"`
	}
	// FailedInput is the input of queue:failed.
	FailedInput struct {
		Limit int `json:"limit,omitzero" validate:"omitempty,min=1,max=1000"`
	}
	// FailedOutput lists the newest failed jobs first.
	FailedOutput struct {
		Jobs []FailedJob `json:"jobs"`
	}
	// WorkInput is the input of queue:work.
	WorkInput struct {
		// Queue is a comma-separated list of the queues of Config.Queues to work, all of
		// them by default.
		Queue string `json:"queue,omitzero"`
		// Workers replaces the number of jobs each of them runs at once.
		Workers       int           `json:"workers,omitzero" validate:"omitempty,min=1,max=10000"`
		StopWhenEmpty bool          `json:"stop-when-empty,omitzero"`
		MaxJobs       int           `json:"max-jobs,omitzero" validate:"omitempty,min=1"`
		MaxTime       time.Duration `json:"max-time,omitzero" validate:"omitempty,min=1ms"`
	}
	// RetryInput is the input of queue:retry.
	RetryInput struct {
		ID  int64 `json:"id,omitzero" validate:"omitempty,min=1"`
		All bool  `json:"all,omitzero"`
	}
	// RetryOutput counts the jobs queue:retry queued again. Skipped ones are unique and
	// another like them is waiting.
	RetryOutput struct {
		Retried int `json:"retried"`
		Skipped int `json:"skipped"`
	}
	// ForgetInput is the input of queue:forget.
	ForgetInput struct {
		ID int64 `json:"id" validate:"required,min=1"`
	}
	// FlushInput is the input of queue:flush.
	FlushInput struct {
		// Older keeps what ended less than this ago, such as 48h.
		Older time.Duration `json:"older,omitzero" validate:"omitempty,min=1ms"`
	}
	// QueueInput names a queue.
	QueueInput struct {
		Queue string `json:"queue" validate:"required"`
	}
	// DeletedOutput counts deleted jobs.
	DeletedOutput struct {
		Deleted int64 `json:"deleted"`
	}
	// StatsOutput is the output of queue:stats.
	StatsOutput struct {
		Queues []Size `json:"queues"`
	}
	// Size counts the jobs of a queue.
	Size struct {
		Queue string `json:"queue" db:"queue"`
		// Waiting jobs are ready to run; Delayed ones have a later time, retries included.
		Waiting int64 `json:"waiting" db:"waiting"`
		Delayed int64 `json:"delayed" db:"delayed"`
		Running int64 `json:"running" db:"running"`
		Failed  int64 `json:"failed" db:"failed"`
		Paused  bool  `json:"paused" db:"paused"`
	}
	// NotFailed is the failure of queue:retry for a job that was not given up.
	NotFailed struct {
		core.NotFound[NotFailed] `message:"no failed job has this ID: see queue:failed"`
	}
	// UnknownQueue is the failure of a command for a queue the database does not know.
	UnknownQueue struct {
		core.NotFound[UnknownQueue] `message:"no worker has ever worked this queue"`
	}
	// NothingToWork is the failure of queue:work without jobs or workers.
	NothingToWork struct {
		core.Invalid[NothingToWork] `message:"nothing to work: bind a command with QUEUE, name queues of QUEUE_QUEUES, and give them at least one worker; QUEUE_DRIVER=sync and discard keep no jobs"`
	}
)

// Console is an extension that adds the commands of Register to an app type of its own:
// embed queue.Console[App] in App.
type Console[S any] struct{ core.Ext[S] }

// Setup registers the commands.
func (*Console[S]) Setup(app *core.App) error { Register(app); return nil }

// Validate accepts either an ID or All.
func (in RetryInput) Validate(context.Context) error {
	if (in.ID != 0) == in.All {
		return core.FieldError{Field: "id", Message: "is required, or else all"}
	}
	return nil
}

// Register adds CLI-only commands to app:
//
//   - queue:work works the queues without serving the other channels, with --queue=a,b,
//     --workers=N, --stop-when-empty, --max-jobs=N and --max-time=1h, after which it lets
//     running jobs finish and exits;
//   - queue:stats counts the jobs of each queue;
//   - queue:failed [--limit=50] lists the jobs that were given up, queue:retry --id=N or
//     --all queues them again, queue:forget --id=N deletes one, and queue:flush
//     [--older=48h] deletes all, with the batches that ended. Failed jobs are kept until
//     then, so run it with --older from a cron job;
//   - queue:pause and queue:resume --queue=a stop and restart the start of new jobs, on
//     every worker, within seconds ("*" for all queues);
//   - queue:clear --queue=a deletes the jobs waiting in a queue.
//
// A job of a batch that queue:forget, queue:flush or queue:clear deletes counts as given
// up: Then does not run, Catch and Finally do, and the other jobs go on.
func Register(app *core.App) {
	app.CLI("queue:work").
		Doc(core.Doc{Summary: "Run queued jobs until interrupted"}).
		Command(func(ctx context.Context, in WorkInput) (core.NoOutput, core.Err[NothingToWork]) {
			err := workCmd(ctx, in)
			return core.NoOutput{}, err
		})
	app.CLI("queue:stats").
		Doc(core.Doc{Summary: "Count the jobs of each queue"}).
		Command(func(ctx context.Context, _ core.NoInput) (StatsOutput, core.NoErrors) {
			sizes, err := Sizes(ctx)
			return StatsOutput{sizes}, err
		})
	app.CLI("queue:failed").
		Doc(core.Doc{Summary: "List the jobs that were given up"}).
		Command(func(ctx context.Context, in FailedInput) (FailedOutput, core.NoErrors) {
			st, err := attached(ctx)
			if err != nil {
				return FailedOutput{}, err
			}
			jobs, err := st.engine.failed(ctx, cmp.Or(in.Limit, 50))
			return FailedOutput{jobs}, err
		})
	app.CLI("queue:retry").
		Doc(core.Doc{Summary: "Queue a failed job, or all of them, again"}).
		Command(func(ctx context.Context, in RetryInput) (RetryOutput, core.Err[NotFailed]) {
			st, err := attached(ctx)
			if err != nil {
				return RetryOutput{}, err
			}
			out, err := st.engine.retry(ctx, in)
			return out, err
		})
	app.CLI("queue:forget").
		Doc(core.Doc{Summary: "Delete a failed job"}).
		Command(func(ctx context.Context, in ForgetInput) (core.NoOutput, core.Err[NotFailed]) {
			n, err := remove(ctx, selection{id: in.ID})
			if err == nil && n == 0 {
				err = NotFailed{}
			}
			return core.NoOutput{}, err
		})
	app.CLI("queue:flush", cli.Confirm("Delete the failed jobs and the batches that ended?")).
		Doc(core.Doc{Summary: "Delete failed jobs and ended batches"}).
		Command(func(ctx context.Context, in FlushInput) (DeletedOutput, core.NoErrors) {
			n, err := remove(ctx, selection{older: in.Older})
			if err == nil {
				_, err = PruneBatches(ctx, in.Older)
			}
			return DeletedOutput{n}, err
		})
	app.CLI("queue:clear", cli.Confirm("Delete the jobs waiting in the queue?")).
		Doc(core.Doc{Summary: "Delete the jobs waiting in a queue"}).
		Command(func(ctx context.Context, in QueueInput) (DeletedOutput, core.NoErrors) {
			n, err := remove(ctx, selection{queue: in.Queue})
			return DeletedOutput{n}, err
		})
	app.CLI("queue:pause").
		Doc(core.Doc{Summary: "Stop starting the jobs of a queue"}).
		Command(func(ctx context.Context, in QueueInput) (core.NoOutput, core.Err[UnknownQueue]) {
			err := pause(ctx, in.Queue, true)
			return core.NoOutput{}, err
		})
	app.CLI("queue:resume").
		Doc(core.Doc{Summary: "Start the jobs of a paused queue again"}).
		Command(func(ctx context.Context, in QueueInput) (core.NoOutput, core.Err[UnknownQueue]) {
			err := pause(ctx, in.Queue, false)
			return core.NoOutput{}, err
		})
}

// attached returns the state of an app with the queue channel.
func attached(ctx context.Context) (*state, error) {
	st, err := module.From(ctx)
	if err == nil && st.jobs == nil {
		err = errors.New("queue: the app has no queue channel: add queue.New() to origo.Config.Channels")
	}
	return st, err
}

func remove(ctx context.Context, which selection) (int64, error) {
	st, err := attached(ctx)
	if err != nil {
		return 0, err
	}
	return st.engine.delete(ctx, which)
}

func pause(ctx context.Context, queue string, on bool) error {
	st, err := attached(ctx)
	if err != nil {
		return err
	}
	return st.engine.pause(ctx, queue, on)
}

func workCmd(ctx context.Context, in WorkInput) error {
	st, err := attached(ctx)
	if err != nil {
		return err
	}
	queues := maps.Clone(st.cfg.Queues)
	if in.Queue != "" {
		clear(queues)
		for name := range strings.SplitSeq(in.Queue, ",") {
			n, ok := st.cfg.Queues[name]
			if !ok {
				return NothingToWork{}
			}
			queues[name] = n
		}
	}
	if in.Workers > 0 {
		for name := range queues {
			queues[name] = in.Workers
		}
	}
	if !st.busy(queues) {
		return NothingToWork{}
	}
	return st.engine.work(ctx, workOptions{queues: queues, stopWhenEmpty: in.StopWhenEmpty, maxJobs: in.MaxJobs, maxTime: in.MaxTime})
}

// open returns the database with the River client on it. Release it.
func (e *stored) open(ctx context.Context) (commit.SQL, *river.Client[*sql.Tx], error) {
	c, err := database(ctx)
	if err != nil {
		return commit.SQL{}, nil, err
	}
	r, err := e.river(c)
	if err != nil {
		c.Release()
		return commit.SQL{}, nil, err
	}
	return c, r, nil
}

// Sizes counts the jobs of each queue that has any or was ever worked, by name.
func Sizes(ctx context.Context) ([]Size, error) {
	st, err := module.From(ctx)
	if err != nil {
		return []Size{}, err
	}
	return st.engine.sizes(ctx)
}

func (*stored) sizes(ctx context.Context) ([]Size, error) {
	out := []Size{}
	c, err := database(ctx)
	if err != nil {
		return out, err
	}
	defer c.Release()
	rows, err := c.Query(ctx, `SELECT COALESCE(q.name, j.queue),
		count(*) FILTER (WHERE state = 'available' OR state IN ('scheduled', 'retryable') AND scheduled_at <= `+now.of(c)+`),
		count(*) FILTER (WHERE state IN ('scheduled', 'retryable') AND scheduled_at > `+now.of(c)+`),
		count(*) FILTER (WHERE state = 'running'),
		count(*) FILTER (WHERE state IN ('discarded', 'cancelled')),
		max(CASE WHEN q.paused_at IS NULL THEN 0 ELSE 1 END) = 1
		FROM river_queue q FULL JOIN river_job j ON j.queue = q.name
		GROUP BY 1 ORDER BY 1`)
	if err != nil {
		return out, fail(ctx, c, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var s Size
		if err := rows.Scan(&s.Queue, &s.Waiting, &s.Delayed, &s.Running, &s.Failed, &s.Paused); err != nil {
			return out, fail(ctx, c, err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return out, fail(ctx, c, err)
	}
	return out, nil
}

func (e *stored) pause(ctx context.Context, queue string, on bool) error {
	c, client, err := e.open(ctx)
	if err != nil {
		return err
	}
	defer c.Release()
	if on {
		err = client.QueuePause(ctx, queue, nil)
	} else {
		err = client.QueueResume(ctx, queue, nil)
	}
	if errors.Is(err, river.ErrNotFound) {
		return UnknownQueue{}
	}
	if err != nil {
		return fail(ctx, c, err)
	}
	return nil
}

func (e *stored) failed(ctx context.Context, limit int) ([]FailedJob, error) {
	out := []FailedJob{}
	c, client, err := e.open(ctx)
	if err != nil {
		return out, err
	}
	defer c.Release()
	res, err := client.JobList(ctx, river.NewJobListParams().First(limit).
		States(rivertype.JobStateDiscarded, rivertype.JobStateCancelled).
		OrderBy(river.JobListOrderByID, river.SortOrderDesc))
	if err != nil {
		return out, fail(ctx, c, err)
	}
	for _, row := range res.Jobs {
		f := FailedJob{ID: row.ID, Job: row.Kind, Queue: row.Queue, Attempts: row.Attempt}
		if row.FinalizedAt != nil {
			f.FailedAt = *row.FinalizedAt
		}
		if n := len(row.Errors); n > 0 {
			f.Error = strings.TrimPrefix(row.Errors[n-1].Error, "JobCancelError: ")
		}
		out = append(out, f)
	}
	return out, nil
}

func (e *stored) retry(ctx context.Context, in RetryInput) (RetryOutput, error) {
	var out RetryOutput
	if !in.All {
		err := e.retryJob(ctx, in.ID)
		if err == nil {
			out.Retried = 1
		}
		return out, err
	}
	c, err := database(ctx)
	if err != nil {
		return out, err
	}
	defer c.Release()
	// Each job after the last one, up to those there are now, so that one that fails
	// again meanwhile is not retried forever.
	var last, end int64
	if err := c.QueryRow(ctx, "SELECT COALESCE(max(id), 0) FROM river_job").Scan(&end); err != nil {
		return out, fail(ctx, c, err)
	}
	for {
		err := c.QueryRow(ctx, "SELECT id FROM river_job WHERE id > $1 AND id <= $2 AND state IN ('discarded', 'cancelled') ORDER BY id LIMIT 1", last, end).Scan(&last)
		if errors.Is(err, sql.ErrNoRows) {
			return out, nil
		}
		if err != nil {
			return out, fail(ctx, c, err)
		}
		err = e.retryJob(ctx, last)
		switch {
		case err == nil:
			out.Retried++
		case errors.Is(err, db.ErrConflict):
			out.Skipped++
		case !errors.Is(err, NotFailed{}):
			return out, err
		}
	}
}

func (e *stored) retryJob(ctx context.Context, id int64) error {
	c, client, err := e.open(ctx)
	if err != nil {
		return err
	}
	c.Release()
	return db.Transaction(db.Connection(ctx, ""), func(ctx context.Context) error {
		c, err := database(ctx)
		if err != nil {
			return err
		}
		defer c.Release()
		// River would also run a completed job again: lock the row, so that no other
		// retry completes it between the check and the update.
		var found int64
		err = c.Tx.QueryRowContext(ctx, "SELECT id FROM river_job WHERE id = $1 AND state IN ('discarded', 'cancelled')"+forUpdate.of(c), id).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return NotFailed{}
		}
		if err == nil && c.Postgres {
			// Against PruneBatches, which would forget a canceled batch.
			_, err = c.Tx.ExecContext(ctx, "SELECT FROM queue_batches WHERE id = (SELECT metadata->'origo'->>'batch' FROM river_job WHERE id = $1) FOR UPDATE", id)
		}
		if err == nil {
			_, err = client.JobRetryTx(ctx, c.Tx, id)
		}
		if err != nil {
			return fail(ctx, c, err)
		}
		return nil
	})
}

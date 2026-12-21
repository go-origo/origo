package queue

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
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
	// RetryInput is the input of queue:retry.
	RetryInput struct {
		ID int64 `json:"id" validate:"required,min=1"`
	}
	// NotFailed is the failure of queue:retry for a job that was not given up.
	NotFailed struct {
		core.NotFound[NotFailed] `message:"no failed job has this ID: see queue:failed"`
	}
)

// Console is an extension that adds the commands of Register to an app type of its own:
// embed queue.Console[App] in App.
type Console[S any] struct{ core.Ext[S] }

// Setup registers the commands.
func (*Console[S]) Setup(app *core.App) error { Register(app); return nil }

// Register adds CLI-only commands to app: queue:work works the queues of
// Config.Queues without serving the other channels, queue:failed [--limit=50] lists the
// jobs that were given up, and queue:retry --id=N queues one of them again.
func Register(app *core.App) {
	app.CLI("queue:work").
		Doc(core.Doc{Summary: "Run queued jobs until interrupted"}).
		Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			st, err := ready(ctx)
			if err != nil {
				return core.NoOutput{}, err
			}
			if !st.busy() {
				return core.NoOutput{}, errors.New("queue: nothing to work: bind a command with Queue and give a queue of QUEUE_QUEUES at least one worker")
			}
			return core.NoOutput{}, st.work(ctx)
		})
	app.CLI("queue:failed").
		Doc(core.Doc{Summary: "List the jobs that were given up"}).
		Command(func(ctx context.Context, in FailedInput) (FailedOutput, core.NoErrors) {
			out, err := failed(ctx, in.Limit)
			return out, err
		})
	app.CLI("queue:retry").
		Doc(core.Doc{Summary: "Queue a failed job again"}).
		Command(func(ctx context.Context, in RetryInput) (core.NoOutput, core.Err[NotFailed]) {
			err := retry(ctx, in.ID)
			return core.NoOutput{}, err
		})
}

// ready returns the state of an app with the queue channel.
func ready(ctx context.Context) (*state, error) {
	st, err := module.From(ctx)
	if err == nil && st.jobs == nil {
		err = errors.New("queue: the app has no queue channel: add queue.New() to origo.Config.Channels")
	}
	return st, err
}

func failed(ctx context.Context, limit int) (FailedOutput, error) {
	out := FailedOutput{Jobs: []FailedJob{}}
	st, err := ready(ctx)
	if err != nil {
		return out, err
	}
	c, err := database(ctx)
	if err != nil {
		return out, err
	}
	defer c.Release()
	client, err := st.river(c.Pool)
	if err != nil {
		return out, err
	}
	if limit == 0 {
		limit = 50
	}
	res, err := client.JobList(ctx, river.NewJobListParams().First(limit).
		States(rivertype.JobStateDiscarded, rivertype.JobStateCancelled).
		OrderBy(river.JobListOrderByID, river.SortOrderDesc))
	if err != nil {
		return out, hint(c.Fail(ctx, err))
	}
	for _, row := range res.Jobs {
		f := FailedJob{ID: row.ID, Job: row.Kind, Queue: row.Queue, Attempts: row.Attempt}
		if row.FinalizedAt != nil {
			f.FailedAt = *row.FinalizedAt
		}
		if n := len(row.Errors); n > 0 {
			f.Error = strings.TrimPrefix(row.Errors[n-1].Error, "JobCancelError: ")
		}
		out.Jobs = append(out.Jobs, f)
	}
	return out, nil
}

func retry(ctx context.Context, id int64) error {
	st, err := ready(ctx)
	if err != nil {
		return err
	}
	c, err := database(ctx)
	if err != nil {
		return err
	}
	defer c.Release()
	client, err := st.river(c.Pool)
	if err != nil {
		return err
	}
	return db.Transaction(ctx, func(ctx context.Context) error {
		c, err := database(ctx)
		if err != nil {
			return err
		}
		defer c.Release()
		// River would also run a completed job again: lock the row, so that no other
		// retry completes it between the check and the update.
		var found int64
		err = c.Tx.QueryRowContext(ctx, "SELECT id FROM river_job WHERE id = $1 AND state IN ('discarded', 'cancelled') FOR UPDATE", id).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return NotFailed{}
		}
		if err == nil {
			_, err = client.JobRetryTx(ctx, c.Tx, id)
		}
		if err != nil {
			return hint(c.Fail(ctx, err))
		}
		return nil
	})
}

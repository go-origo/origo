package queue

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/commit"
)

// Batch is a group of jobs that run in any order, and jobs to queue after them.
type Batch struct {
	Name string
	Jobs []Pending
	// Then runs once every job succeeded, Catch when the first one is given up, and
	// Finally once each has succeeded or was given up. A failed job does not stop the
	// others: call CancelBatch for that.
	Then, Catch, Finally []Pending
}

// callbacks are the jobs of a stored batch.
type callbacks struct {
	Then    []link `json:"then,omitzero"`
	Catch   []link `json:"catch,omitzero"`
	Finally []link `json:"finally,omitzero"`
}

// Dispatch queues the jobs, all or none, and returns the ID of the batch, for FindBatch
// and CancelBatch. Its tables come from Migrate. A job whose worker dies during its last
// attempt is never counted, so its batch stays unfinished until queue:retry reruns it, or
// queue:forget or queue:flush deletes it.
func (b Batch) Dispatch(ctx context.Context) (string, error) {
	st, err := attached(ctx)
	if err != nil {
		return "", err
	}
	if len(b.Jobs) == 0 {
		return "", errors.New("queue: a batch needs at least one job")
	}
	jobs, err := st.prepareAll(b.Jobs, false)
	if err != nil {
		return "", err
	}
	id := rand.Text()
	fake := st.faked(jobs[0].job.name)
	for i := range jobs {
		j := &jobs[i]
		if j.d.Unique || j.d.debounced {
			return "", fmt.Errorf("queue: job %q: a job of a batch can't be unique or debounced", j.job.name)
		}
		if st.faked(j.job.name) != fake {
			return "", errors.New("queue: queuetest must record either every job of a batch or none")
		}
		j.meta.Batch, j.d.Batch = id, id
	}
	var after callbacks
	for _, c := range []struct {
		from []Pending
		to   *[]link
	}{{b.Then, &after.Then}, {b.Catch, &after.Catch}, {b.Finally, &after.Finally}} {
		rs, err := st.prepareAll(c.from, true)
		if err != nil {
			return "", err
		}
		*c.to = links(rs)
	}
	if fake {
		return id, st.insert(ctx, jobs)
	}
	data, err := channel.MarshalJSON(after)
	if err != nil {
		return "", fmt.Errorf("queue: %w", err)
	}
	err = inTx(ctx, func(ctx context.Context) error {
		err := use(ctx, func(c commit.SQL) error {
			_, err := c.Tx.ExecContext(ctx, "INSERT INTO queue_batches (id, name, total, pending, callbacks) VALUES ($1, $2, $3, $3, $4::jsonb)", id, b.Name, len(jobs), string(data))
			return err
		})
		if err != nil {
			return err
		}
		return st.insert(ctx, jobs)
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// inTx runs f in the transaction of ctx on the default connection, or in one of its own.
func inTx(ctx context.Context, f func(context.Context) error) error {
	c, err := database(ctx)
	if err != nil {
		return err
	}
	c.Release()
	if c.Foreign {
		return errForeign
	}
	return db.Transaction(db.Connection(ctx, ""), f)
}

// use runs f with the database of ctx, whose transaction takes one user at a time: f must
// not dispatch.
func use(ctx context.Context, f func(commit.SQL) error) error {
	c, err := database(ctx)
	if err != nil {
		return err
	}
	defer c.Release()
	if err := f(c); err != nil {
		return hint(c.Fail(ctx, err))
	}
	return nil
}

// BatchStatus is the progress of a batch.
type BatchStatus struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Total int    `json:"total"`
	// Pending jobs have neither succeeded nor been given up; Failed ones were given up.
	Pending    int       `json:"pending"`
	Failed     int       `json:"failed"`
	CreatedAt  time.Time `json:"created_at"`
	CanceledAt time.Time `json:"canceled_at,omitzero"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
}

// ErrNoBatch is the error of FindBatch and CancelBatch for an unknown ID, also that of a
// batch queue:flush or PruneBatches deleted.
var ErrNoBatch = errors.New("queue: no batch has this ID")

// FindBatch returns the progress of a batch.
func FindBatch(ctx context.Context, id string) (BatchStatus, error) {
	b := BatchStatus{ID: id}
	c, err := database(ctx)
	if err != nil {
		return b, err
	}
	defer c.Release()
	var canceled, finished sql.NullTime
	err = c.QueryRow(ctx, "SELECT name, total, pending - cardinality(failed), cardinality(failed), created_at, canceled_at, finished_at FROM queue_batches WHERE id = $1", id).
		Scan(&b.Name, &b.Total, &b.Pending, &b.Failed, &b.CreatedAt, &canceled, &finished)
	if errors.Is(err, sql.ErrNoRows) {
		return b, ErrNoBatch
	}
	if err != nil {
		return b, hint(c.Fail(ctx, err))
	}
	b.CanceledAt, b.FinishedAt = canceled.Time, finished.Time
	return b, nil
}

// CancelBatch skips the jobs of a batch that have not started, and the rest of its
// chains. Then does not run any more; Finally does, once every job is skipped or ended.
func CancelBatch(ctx context.Context, id string) error {
	c, err := database(ctx)
	if err != nil {
		return err
	}
	defer c.Release()
	res, err := c.Exec(ctx, "UPDATE queue_batches SET canceled_at = COALESCE(canceled_at, now()) WHERE id = $1", id)
	if err != nil {
		return hint(c.Fail(ctx, err))
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNoBatch
	}
	return nil
}

func batchCanceled(ctx context.Context, id string) (bool, error) {
	b, err := FindBatch(ctx, id)
	if errors.Is(err, ErrNoBatch) {
		return false, nil
	}
	return !b.CanceledAt.IsZero(), err
}

// complete marks a job that ran, or was skipped, as completed, and in the same
// transaction queues what comes after it.
func (st *state) complete(ctx context.Context, rj *river.Job[payload], m meta, skipped bool) error {
	return inTx(ctx, func(ctx context.Context) error {
		if err := own(ctx, rj); err != nil {
			return err
		}
		if err := use(ctx, func(c commit.SQL) error {
			_, err := river.JobCompleteTx[*riverdatabasesql.Driver](ctx, c.Tx, rj)
			return err
		}); err != nil {
			return err
		}
		last := skipped || len(m.Chain) == 0
		if !last {
			next, err := st.follow(m.Chain, m.Batch)
			if err != nil {
				return err
			}
			if err := st.insert(ctx, []ready{next}); err != nil {
				return err
			}
		}
		if m.Batch == "" {
			return nil
		}
		done := 0
		if last {
			done = 1
		}
		return st.settle(ctx, m.Batch, "UPDATE queue_batches SET failed = array_remove(failed, $2), pending = pending - $3 WHERE id = $1", rj.ID, done)
	})
}

// errStale is that of an attempt River rescued as stuck while it was still running.
var errStale = errors.New("queue: another attempt took over this job, so the outcome of this one is dropped")

// own locks the job of rj and fails with errStale unless this attempt still runs it,
// which River's completion does not check. attempted_at tells apart two attempts of the
// same number, which a snooze gives back.
func own(ctx context.Context, rj *river.Job[payload]) error {
	stale := false
	err := use(ctx, func(c commit.SQL) error {
		var one int
		err := c.Tx.QueryRowContext(ctx, "SELECT 1 FROM river_job WHERE id = $1 AND state = 'running' AND attempt = $2 AND attempted_at = $3 FOR UPDATE",
			rj.ID, rj.Attempt, rj.AttemptedAt).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			stale, err = true, nil
		}
		return err
	})
	if stale {
		return errStale
	}
	return err
}

// giveUp counts a job of a batch that failed for good, once.
func (st *state) giveUp(ctx context.Context, rj *river.Job[payload], batch string) error {
	return inTx(ctx, func(ctx context.Context) error {
		if err := own(ctx, rj); err != nil {
			return err
		}
		return st.settle(ctx, batch, "UPDATE queue_batches SET failed = array_append(failed, $2) WHERE id = $1 AND NOT $2 = ANY(failed)", rj.ID)
	})
}

// discard deletes the jobs that match where. Those of a batch count as given up, unless
// they were already.
func discard(ctx context.Context, where string, arg any) (int64, error) {
	st, err := attached(ctx)
	if err != nil {
		return 0, err
	}
	var deleted int64
	err = inTx(ctx, func(ctx context.Context) error {
		type group struct {
			batch, ids string
			n          int64
		}
		var groups []group
		if err := use(ctx, func(c commit.SQL) error {
			rows, err := c.Tx.QueryContext(ctx, "WITH d AS (DELETE FROM river_job WHERE "+where+" RETURNING id, metadata->'origo'->>'batch' AS batch) "+ //nolint:gosec // where is a constant of this package
				"SELECT COALESCE(batch, ''), string_agg(id::text, ','), count(*) FROM d GROUP BY 1 ORDER BY 1", arg)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var g group
				if err := rows.Scan(&g.batch, &g.ids, &g.n); err != nil {
					return err
				}
				groups = append(groups, g)
			}
			return rows.Err()
		}); err != nil {
			return err
		}
		// After every delete, so that none takes a callback queued here.
		for _, g := range groups {
			deleted += g.n
			if g.batch == "" {
				continue
			}
			// A job that failed and was retried is in failed already.
			if err := st.settle(ctx, g.batch, "UPDATE queue_batches SET failed = ARRAY(SELECT DISTINCT unnest(failed || string_to_array($2, ',')::bigint[])) WHERE id = $1", g.ids); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// PruneBatches deletes the batches that finished more than olderThan ago, and returns how
// many: run it from a cron job. A batch with a job that queue:retry queued again, or what
// follows it in its chain, is kept until that ends. A failed job of a deleted batch can
// still be retried, but nothing counts it.
func PruneBatches(ctx context.Context, olderThan time.Duration) (int64, error) {
	if olderThan < 0 {
		return 0, errors.New("queue: PruneBatches needs a duration of zero or more")
	}
	const ended = " FROM queue_batches WHERE finished_at <= now() - $1 * interval '1 second'"
	var n int64
	err := inTx(ctx, func(ctx context.Context) error {
		return use(ctx, func(c commit.SQL) error {
			// Locked first: queue:retry holds the row of its batch, so the DELETE, a later
			// statement, sees the job it queued.
			if _, err := c.Tx.ExecContext(ctx, "SELECT"+ended+" ORDER BY id FOR UPDATE", olderThan.Seconds()); err != nil {
				return err
			}
			res, err := c.Tx.ExecContext(ctx, "DELETE"+ended+` AND id NOT IN (SELECT metadata->'origo'->>'batch' FROM river_job
				WHERE state NOT IN ('completed', 'discarded', 'cancelled') AND metadata->'origo'->>'batch' IS NOT NULL)`, olderThan.Seconds())
			if err != nil {
				return err
			}
			n, err = res.RowsAffected()
			return err
		})
	})
	return n, err
}

// settle applies update to a batch and queues the callbacks it is time for. The row
// stays locked until the commit, so each runs once.
func (st *state) settle(ctx context.Context, batch, update string, args ...any) error {
	var pending, failed int
	var canceled, caught, finished bool
	var data []byte
	found := true
	if err := use(ctx, func(c commit.SQL) error {
		err := c.Tx.QueryRowContext(ctx, update+" RETURNING pending, cardinality(failed), canceled_at IS NOT NULL, caught, finished_at IS NOT NULL, callbacks", append([]any{batch}, args...)...).
			Scan(&pending, &failed, &canceled, &caught, &finished, &data)
		if errors.Is(err, sql.ErrNoRows) {
			found, err = false, nil
		}
		return err
	}); err != nil || !found { // counted already, or deleted
		return err
	}
	var after callbacks
	if err := channel.UnmarshalJSON(data, &after); err != nil {
		return err
	}
	var run []link
	if failed > 0 && !caught {
		run, caught = append(run, after.Catch...), true
	}
	if pending == 0 && !canceled {
		run = append(run, after.Then...)
	}
	if pending == failed && !finished {
		run, finished = append(run, after.Finally...), true
	}
	if err := use(ctx, func(c commit.SQL) error {
		_, err := c.Tx.ExecContext(ctx, "UPDATE queue_batches SET caught = $2, finished_at = CASE WHEN $3 THEN COALESCE(finished_at, now()) END WHERE id = $1", batch, caught, finished)
		return err
	}); err != nil {
		return err
	}
	for _, l := range run {
		r, err := st.follow([]link{l}, "")
		if err != nil {
			// The job is done: failing here would run it again for a callback nobody can.
			slog.ErrorContext(ctx, "queue: batch callback dropped", "batch", batch, "error", err)
			continue
		}
		if err := st.insert(ctx, []ready{r}); err != nil {
			return err
		}
	}
	return nil
}

const batchTable = `CREATE TABLE IF NOT EXISTS queue_batches (
	id text PRIMARY KEY,
	name text NOT NULL,
	total bigint NOT NULL,
	pending bigint NOT NULL,
	failed bigint[] NOT NULL DEFAULT '{}',
	caught boolean NOT NULL DEFAULT false,
	callbacks jsonb NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now(),
	canceled_at timestamptz,
	finished_at timestamptz
)`

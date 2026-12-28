package queue

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"sync"
	"time"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/commit"
)

// inline is the engine of the sync driver, which runs jobs inside Dispatch, and of
// discard, which drops them. It ignores what needs a store: Delay, At, Unique, Debounce.
type inline struct {
	st      *state
	discard bool

	mu      sync.Mutex
	batches map[string]*inlineBatch
}

type inlineBatch struct {
	BatchStatus
	progress
	after callbacks
}

// maxNested stops a job that dispatches itself without end. That many take about 128 MB of
// stack, and the process dies near 1 GB.
const maxNested = 10_000

type nestedKey struct{}

func (e *inline) insert(ctx context.Context, rs []ready) error {
	return e.take(ctx, func(ctx context.Context) error { return e.runAll(ctx, rs) })
}

// take calls run now, or after the commit in a transaction, unless the jobs are dropped.
func (e *inline) take(ctx context.Context, run func(context.Context) error) error {
	if err := checkForeign(ctx); err != nil || e.discard {
		return err
	}
	inTx := commit.From(ctx) != nil
	return db.AfterCommit(ctx, func(ctx context.Context) error {
		if inTx {
			// db.AfterCommit allows 30 seconds to all the work of a transaction together. A job
			// has its own Timeout, and nobody could run it again.
			ctx = context.WithoutCancel(ctx)
		}
		return run(ctx)
	})
}

// runAll runs every job, whatever the others return, as workers do.
func (e *inline) runAll(ctx context.Context, rs []ready) error {
	if len(rs) == 1 { // nested jobs must not grow a chain of joined errors
		return e.run(ctx, rs[0])
	}
	var errs []error
	for _, r := range rs {
		errs = append(errs, e.run(ctx, r))
	}
	return errors.Join(errs...)
}

// run runs a job and what follows it.
func (e *inline) run(ctx context.Context, r ready) error {
	outcome, err := e.attempt(ctx, r)
	if err != nil && !ranInside(err) {
		err = channel.JobError{Err: fmt.Errorf("queue: job %q: %w", r.job.name, err)}
	}
	if outcome == Succeeded && len(r.meta.Chain) > 0 {
		next, err := e.st.follow(r.meta.Chain, r.meta.Batch)
		if err != nil {
			return err
		}
		return e.st.insert(ctx, []ready{next})
	}
	if r.meta.Batch == "" {
		return err
	}
	return errors.Join(err, e.settle(ctx, r.meta.Batch, outcome))
}

// ranInside reports whether err is that of a job which the one that returned it dispatched.
func ranInside(err error) bool {
	_, ok := errors.AsType[channel.JobError](err)
	return ok
}

// attempt runs a job once.
func (e *inline) attempt(ctx context.Context, r ready) (Outcome, error) {
	nested, _ := ctx.Value(nestedKey{}).(int)
	if nested == maxNested {
		return Failed, fmt.Errorf("%d jobs dispatched each other: with QUEUE_DRIVER=sync one that dispatches itself never ends", maxNested)
	}
	at := Attempt{ID: rand.Int64N(1<<53-1) + 1, Job: r.job.name, Queue: r.d.Queue, Number: 1, Max: 1} //nolint:gosec // G404: an ID, not a secret
	start := time.Now()
	// The job sees what it would on a worker, nothing of the caller but its cancellation.
	base := context.WithValue(e.st.built.AppContext(channel.Key{}, context.Background()), nestedKey{}, nested+1)
	outcome, err := Skipped, error(nil)
	if b, _ := e.findBatch(ctx, r.meta.Batch); b.CanceledAt.IsZero() {
		run, cancel := context.WithCancel(base)
		defer cancel()
		defer context.AfterFunc(ctx, cancel)()
		if r.job.timeout != NoTimeout {
			run, cancel = context.WithTimeout(run, r.job.timeout)
			defer cancel()
		}
		var wait time.Duration
		// The error is not reported here: Dispatch returns it, and its caller does that once.
		outcome, wait, _, err = e.st.attempt(run, r.job, r.data, at) //nolint:contextcheck // see above
		if outcome == Snoozed && !ranInside(err) {
			err = fmt.Errorf("it asked to run again in %v, but QUEUE_DRIVER=sync runs a job once: %w", wait, err)
		}
		if err != nil {
			outcome = Failed
		}
	}
	after, cancel := context.WithTimeout(base, 30*time.Second)
	defer cancel()
	e.st.ended(after, r.job, r.data, at, outcome, time.Since(start), err) //nolint:contextcheck // see above
	return outcome, err
}

// settle counts a job of a batch that ended, and runs the callbacks it is time for.
func (e *inline) settle(ctx context.Context, batch string, o Outcome) error {
	e.mu.Lock()
	b := e.batches[batch]
	if b == nil {
		e.mu.Unlock()
		return nil
	}
	if o == Failed {
		b.failed++
	} else {
		b.pending--
	}
	run := b.due(b.after)
	if b.finished && b.FinishedAt.IsZero() {
		b.FinishedAt = time.Now()
	}
	e.mu.Unlock()
	var errs []error
	for _, l := range run {
		r, err := e.st.follow([]link{l}, "")
		if err == nil {
			err = e.st.insert(ctx, []ready{r})
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (e *inline) startBatch(ctx context.Context, b batch) error {
	return e.take(ctx, func(ctx context.Context) error {
		_, _ = e.pruneBatches(ctx, retention)
		e.mu.Lock()
		if e.batches == nil {
			e.batches = map[string]*inlineBatch{}
		}
		e.batches[b.id] = &inlineBatch{
			BatchStatus: BatchStatus{ID: b.id, Name: b.name, Total: len(b.jobs), CreatedAt: time.Now()},
			progress:    progress{pending: len(b.jobs)}, after: b.after,
		}
		e.mu.Unlock()
		return e.runAll(ctx, b.jobs)
	})
}

func (e *inline) findBatch(_ context.Context, id string) (BatchStatus, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	b := e.batches[id]
	if b == nil {
		return BatchStatus{ID: id}, ErrNoBatch
	}
	out := b.BatchStatus
	out.Pending, out.Failed = b.pending-b.failed, b.failed
	return out, nil
}

func (e *inline) cancelBatch(_ context.Context, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	b := e.batches[id]
	if b == nil {
		return ErrNoBatch
	}
	if !b.canceled {
		b.canceled, b.CanceledAt = true, time.Now()
	}
	return nil
}

func (e *inline) pruneBatches(_ context.Context, olderThan time.Duration) (int64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := len(e.batches)
	maps.DeleteFunc(e.batches, func(_ string, b *inlineBatch) bool {
		return b.finished && time.Since(b.FinishedAt) >= olderThan
	})
	return int64(n - len(e.batches)), nil
}

// It keeps no job, so there is none to work, count, list or change.

func (*inline) work(context.Context, workOptions) error { return NothingToWork{} }

func (*inline) sizes(context.Context) ([]Size, error) { return []Size{}, nil }

func (*inline) failed(context.Context, int) ([]FailedJob, error) { return []FailedJob{}, nil }

func (*inline) retry(_ context.Context, in RetryInput) (RetryOutput, error) {
	if in.All {
		return RetryOutput{}, nil
	}
	return RetryOutput{}, NotFailed{}
}

func (*inline) delete(context.Context, selection) (int64, error) { return 0, nil }

func (*inline) pause(context.Context, string, bool) error { return UnknownQueue{} }

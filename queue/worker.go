package queue

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/internal/channel"
)

const (
	// lease is how long after its last heartbeat the jobs of a dead worker run again.
	lease     = time.Minute
	heartbeat = 15 * time.Second
	// unknownWait is how long a job this app does not bind is left to workers that do.
	unknownWait = 10 * time.Second
	// settleTimeout is how long a worker tries to store how a job ended, and then has for
	// what follows. The lease lasts longer: at least 45 seconds after the last heartbeat.
	settleTimeout = 30 * time.Second
)

// leased is the engine of a Store: it keeps the jobs, and the workers here run them.
type leased struct {
	st    *state
	store Store
}

// body is the payload of a Record.
type body struct {
	Input jsontext.Value `json:"input"`
	Chain []link         `json:"chain,omitzero"`
}

// insert stores rs after the commit of a transaction, which the store can't join.
func (e *leased) insert(ctx context.Context, rs []ready) error {
	if err := checkForeign(ctx); err != nil {
		return err
	}
	records := make([]Record, len(rs))
	for i, r := range rs {
		var err error
		if records[i], err = r.record(core.Now(ctx)); err != nil {
			return err
		}
	}
	return db.AfterCommit(ctx, func(ctx context.Context) error { return failStore(e.store.Push(ctx, records)) })
}

func (r ready) record(now time.Time) (Record, error) {
	payload, err := channel.MarshalJSON(body{r.data, r.meta.Chain})
	if err != nil {
		return Record{}, fmt.Errorf("queue: job %q: %w", r.job.name, err)
	}
	out := Record{Job: r.job.name, Queue: r.d.Queue, Payload: payload, Priority: r.job.priority, At: r.d.At, Max: r.job.attempts}
	if r.d.debounced {
		out.DebounceKey, out.DebounceLimit = digest(r.job.name, r.d.Debounce), r.d.maxWait
	}
	if r.d.Unique {
		by := []string{r.job.name, "input", string(r.data)}
		if r.d.Key != "" {
			by[1], by[2] = "key", r.d.Key
		}
		if r.d.Within > 0 {
			if !r.d.At.IsZero() {
				now = r.d.At
			}
			start := now.UTC().Truncate(r.d.Within)
			out.UniqueUntil = start.Add(r.d.Within)
			by = append(by, r.d.Within.String(), start.Format(time.RFC3339))
		}
		out.UniqueKey = digest(by...)
	}
	return out, nil
}

// digest returns a key of a fixed length that only the same parts have.
func digest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "%d:%s", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func failStore(err error) error {
	if err != nil {
		return fmt.Errorf("queue: %w", err)
	}
	return nil
}

func (e *leased) work(ctx context.Context, o workOptions) error {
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
	if st.cfg.Store == nil && st.cfg.Prefix == "" {
		slog.WarnContext(ctx, "queue: "+noPrefix)
	}
	// Workers only log a server they can't reach: fail at once instead.
	if _, err := e.store.Sizes(ctx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return failStore(err)
	}
	jobs, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	context.AfterFunc(ctx, func() { time.AfterFunc(st.cfg.ShutdownTimeout, cancel) })
	if o.stopWhenEmpty {
		go stopWhenEmpty(ctx, stop, st.cfg.PollInterval, func() (bool, error) { return e.busy(ctx, o.queues) })
	}
	var wg sync.WaitGroup
	for name, n := range o.queues {
		if n > 0 {
			wg.Go(func() { e.serve(ctx, jobs, name, n, done) })
		}
	}
	wg.Wait()
	return nil
}

// busy reports whether a job of queues runs or is ready to.
func (e *leased) busy(ctx context.Context, queues map[string]int) (bool, error) {
	sizes, err := e.store.Sizes(ctx)
	for _, s := range sizes {
		if queues[s.Queue] > 0 && (s.Running > 0 || s.Waiting > 0 && !s.Paused) {
			return true, nil
		}
	}
	return false, err
}

// serve runs up to n jobs of a queue at once until ctx ends, and waits for them. They run
// with a context derived from jobs.
func (e *leased) serve(ctx, jobs context.Context, queue string, n int, done func()) {
	ended := make(chan struct{}, n)
	free := n
	for ctx.Err() == nil {
		if free > 0 {
			// Whatever a stopped worker asked for is reserved: without its jobs they would wait
			// for the end of their lease and lose an attempt.
			reserving, cancel := context.WithTimeout(jobs, 30*time.Second)
			reserved, err := e.store.Reserve(reserving, queue, free, lease)
			cancel()
			if err != nil {
				slog.ErrorContext(ctx, "queue: look for jobs", "queue", queue, "error", err)
			}
			for _, r := range reserved {
				free--
				go func() {
					defer func() {
						// A bug in one job must not end the process, which may serve HTTP too.
						if p := recover(); p != nil {
							slog.ErrorContext(jobs, "queue: panic in the worker", "job", r.Job, "id", r.ID, "panic", p, "stack", string(debug.Stack()))
						}
						ended <- struct{}{}
					}()
					e.run(jobs, r, done)
				}()
			}
		}
		select {
		case <-ctx.Done():
		case <-ended:
			free++
		case <-time.After(e.st.cfg.PollInterval):
		}
	}
	for ; free < n; free++ {
		<-ended
	}
}

// errLost fails a job that is out of attempts although none of them failed: its worker
// died, or could not reach the store when the job ended.
var errLost = errors.New("queue: no attempt is left, and how the last one ended was not stored")

// run runs an attempt, then what depends on its outcome.
func (e *leased) run(ctx context.Context, r Reserved, done func()) {
	st, start := e.st, time.Now()
	j := st.jobs[r.Job]
	if j == nil || st.faked(r.Job) {
		if _, err := e.end(ctx, r, End{Outcome: Snoozed, At: start.Add(unknownWait)}); err != nil {
			slog.ErrorContext(ctx, "queue: put back a job of another release", "job", r.Job, "id", r.ID, "error", err)
		}
		return
	}
	defer done()
	release := e.hold(ctx, r)
	defer release() // also when the job ends its goroutine
	at := Attempt{ID: r.ID, Job: r.Job, Queue: r.Queue, Number: r.Attempt, Max: r.Max}
	var b body
	var next ready
	// What to report err with, or nil when the job declares it.
	reporting := context.WithValue(ctx, attemptKey{}, at)
	unexpected := reporting
	outcome, wait, err := Retrying, time.Duration(0), channel.UnmarshalJSON(r.Payload, &b)
	if err == nil && len(b.Chain) > 0 {
		// Before the job runs: a worker of an older release may not have the next one.
		next, err = st.follow(b.Chain, "")
	}
	switch {
	case r.Attempt > r.Max:
		outcome, err = Failed, errLost
	case err == nil:
		run, cancel := ctx, context.CancelFunc(func() {})
		if j.timeout != NoTimeout {
			run, cancel = context.WithTimeout(ctx, j.timeout)
		}
		outcome, wait, unexpected, err = st.attempt(run, j, b.Input, at)
		cancel()
	}
	if outcome == Retrying && r.Attempt >= r.Max {
		outcome = Failed
	}

	release()
	held, serr := e.settle(ctx, r, outcome, wait, err, next)
	switch {
	case serr != nil: // the job runs again once its lease ends
		outcome, err = Retrying, errors.Join(fmt.Errorf("queue: store how the job ended: %w", serr), err)
		unexpected = reporting
	case !held:
		outcome, err = Snoozed, errStale
	}
	st.logFailure(ctx, unexpected, j, at, outcome, err)
	logPutOff(ctx, at, outcome, wait, err)
	// The time limit of the job does not cut what follows it.
	rest, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	st.ended(rest, j, b.Input, at, outcome, time.Since(start), err)
}

// settle ends the attempt of r and queues next, the job of a chain that follows it.
func (e *leased) settle(ctx context.Context, r Reserved, o Outcome, wait time.Duration, cause error, next ready) (bool, error) {
	end := End{Outcome: o}
	var faked []ready
	switch {
	case o == Snoozed:
		end.At = after(wait)
	case o == Retrying:
		end.At = e.st.jobs[r.Job].retryAt(r.Attempt)
	case o == Succeeded && next.job != nil:
		if rs := timed(ctx, []ready{next}); e.st.faked(next.job.name) {
			faked = rs
		} else {
			record, err := rs[0].record(core.Now(ctx))
			if err != nil {
				return false, err
			}
			end.Next = []Record{record}
		}
	}
	if o == Retrying || o == Failed {
		end.Error = cause.Error()
	}
	held, err := e.end(ctx, r, end)
	if err == nil && held && faked != nil {
		err = e.st.insertFake(ctx, faked)
	}
	return held, err
}

// end settles r, and tries again while the store fails: a job that ran must not run a
// second time, or count as lost, because its server restarted meanwhile.
func (e *leased) end(ctx context.Context, r Reserved, end End) (held bool, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	for wait := 100 * time.Millisecond; ; wait = min(2*wait, 3*time.Second) {
		held, serr := e.store.Settle(ctx, r, end)
		if serr == nil {
			// After an error, not held most likely means that the store did it and only the
			// answer was lost.
			return held || err != nil, nil
		}
		err = cmp.Or(err, serr)
		select {
		case <-ctx.Done():
			return false, err
		case <-time.After(wait):
		}
	}
}

// hold renews the lease of r until release is called.
func (e *leased) hold(ctx context.Context, r Reserved) (release func()) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	var wg sync.WaitGroup
	wg.Go(func() {
		tick := time.NewTicker(heartbeat)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			held, err := e.store.Renew(ctx, r, lease)
			switch {
			case ctx.Err() != nil:
				return
			case err != nil:
				slog.WarnContext(ctx, "queue: renew the lease of a job", "job", r.Job, "id", r.ID, "error", err)
			case !held:
				slog.WarnContext(ctx, "queue: another worker took over a job whose lease ended, so it may run twice", "job", r.Job, "id", r.ID)
				return
			}
		}
	})
	return func() {
		cancel()
		wg.Wait()
	}
}

// retryAt is when a job runs again after its nth attempt failed: by Backoff, or by the
// schedule of the database driver.
func (j *job) retryAt(n int) time.Time {
	if len(j.backoff) > 0 {
		return after(j.backoff[min(n, len(j.backoff))-1])
	}
	return (&river.DefaultClientRetryPolicy{}).NextRetry(&rivertype.JobRow{Errors: make([]rivertype.AttemptError, n-1)})
}

// after is zero for no wait: the clock of the store may be behind this one, and the job
// would miss the next Reserve.
func after(wait time.Duration) time.Time {
	if wait <= 0 {
		return time.Time{}
	}
	return time.Now().Add(wait)
}

func (e *leased) sizes(ctx context.Context) ([]Size, error) {
	sizes, err := e.store.Sizes(ctx)
	return append([]Size{}, sizes...), failStore(err)
}

func (e *leased) failed(ctx context.Context, limit int) ([]FailedJob, error) {
	jobs, err := e.store.Failed(ctx, limit)
	return append([]FailedJob{}, jobs...), failStore(err)
}

func (e *leased) retry(ctx context.Context, in RetryInput) (RetryOutput, error) {
	out, err := e.store.Retry(ctx, in.ID)
	if err == nil && !in.All && out == (RetryOutput{}) {
		return out, NotFailed{}
	}
	return out, failStore(err)
}

func (e *leased) delete(ctx context.Context, which selection) (int64, error) {
	var n int64
	var err error
	switch {
	case which.queue != "":
		n, err = e.store.Clear(ctx, which.queue)
	case which.id != 0:
		var found bool
		if found, err = e.store.Forget(ctx, which.id); found {
			n = 1
		}
	default:
		n, err = e.store.Flush(ctx, which.older)
	}
	return n, failStore(err)
}

// pause takes "*" for every queue, as River does.
func (e *leased) pause(ctx context.Context, queue string, on bool) error {
	sizes, err := e.store.Sizes(ctx)
	if err != nil {
		return failStore(err)
	}
	known := false
	for _, s := range sizes {
		if queue == "*" || queue == s.Queue {
			known = true
			if err := e.store.Pause(ctx, s.Queue, on); err != nil {
				return failStore(err)
			}
		}
	}
	if !known {
		return UnknownQueue{}
	}
	return nil
}

// A Store does not count the jobs of a batch, so there are no batches.

func (*leased) startBatch(context.Context, batch) error {
	return fmt.Errorf("queue: a Batch needs QUEUE_DRIVER=database: %w", errors.ErrUnsupported)
}

func (*leased) findBatch(_ context.Context, id string) (BatchStatus, error) {
	return BatchStatus{ID: id}, ErrNoBatch
}

func (*leased) cancelBatch(context.Context, string) error { return ErrNoBatch }

func (*leased) pruneBatches(context.Context, time.Duration) (int64, error) { return 0, nil }

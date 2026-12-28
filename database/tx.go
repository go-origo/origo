package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"sync"
	"time"

	"github.com/go-origo/origo/database/internal/plan"
	"github.com/go-origo/origo/internal/commit"
)

// TxOption configures Transaction.
type TxOption struct {
	kind uint8
	n    int
	iso  sql.IsolationLevel
}

const (
	optAttempts uint8 = iota + 1
	optIsolation
)

// Attempts runs the transaction up to n times while it fails with a
// serialization failure or deadlock the database confirmed as rolled back
// (SQLSTATE 40001 or 40P01; on SQLite, SQLITE_BUSY, also when BEGIN could
// not take the write lock within the busy timeout). Default 1. Build every
// value the callback changes inside it, since each attempt starts over, and
// keep external side effects in AfterCommit.
func Attempts(n int) TxOption { return TxOption{kind: optAttempts, n: n} }

// Isolation sets the isolation level. Default: the database's. SQLite
// transactions are serializable whatever the level.
func Isolation(level sql.IsolationLevel) TxOption {
	return TxOption{kind: optIsolation, iso: level}
}

type txOptions struct {
	attempts int
	iso      sql.IsolationLevel
}

func parseOptions(opts []TxOption) (txOptions, error) {
	o := txOptions{attempts: 1}
	var seenAttempts, seenIso bool
	for _, x := range opts {
		switch x.kind {
		case optAttempts:
			if x.n < 1 {
				return o, plan.Fail(ErrInvalidQuery, "transaction", "", "Attempts must be at least 1")
			}
			if seenAttempts && x.n != o.attempts {
				return o, plan.Fail(ErrInvalidQuery, "transaction", "", "contradictory Attempts")
			}
			o.attempts, seenAttempts = x.n, true
		case optIsolation:
			if x.iso < sql.LevelDefault || x.iso > sql.LevelLinearizable {
				return o, plan.Fail(ErrInvalidQuery, "transaction", "", "invalid Isolation")
			}
			if seenIso && x.iso != o.iso {
				return o, plan.Fail(ErrInvalidQuery, "transaction", "", "contradictory Isolation")
			}
			o.iso, seenIso = x.iso, true
		default:
			return o, plan.Fail(ErrInvalidQuery, "transaction", "", "zero TxOption")
		}
	}
	return o, nil
}

// root is one attempt of an outer transaction.
type root struct {
	mu           sync.Mutex
	tx           *sql.Tx
	ended        bool
	rollbackOnly bool // a savepoint could not be cleaned up, or the database aborted the transaction
	retry        bool // a statement failed with a retryable SQLSTATE
	seq          int
	// borrowed is set for a transaction its owner commits, such as a
	// migration's: work deferred to the commit cannot be trusted to run.
	borrowed bool
}

// frame is the outer transaction or one savepoint. Its fields are guarded by
// root.mu, which is never held while running SQL or user code.
type frame struct {
	st        *state
	root      *root
	ended     bool
	busy      bool // an operation is running on this frame
	child     bool // a savepoint frame owns the transaction
	callbacks []deferred
}

// deferred is after-commit work with the context it was registered with,
// whose values (such as those of a nested command) it runs with.
type deferred struct {
	ctx context.Context
	fn  func(context.Context) error
}

// errBorrowed rejects deferred work in a context whose owner commits, or
// that runs outside any transaction, such as a migration's.
func errBorrowed() error {
	return plan.Fail(ErrUnsupported, "transaction", "", "AfterCommit and event dispatch are not available in a migration, which commits after it returns")
}

// Defer implements commit.Binding: fn runs after the outermost commit, and
// never when this frame or an enclosing one rolls back. A ctx of another
// app fails, as its statements would.
func (f *frame) Defer(ctx context.Context, fn func(context.Context) error) error {
	if st, err := module.From(ctx); err != nil || st != f.st.app {
		return plan.Fail(ErrTransactionEnded, "", "", "the transaction belongs to another app")
	}
	f.root.mu.Lock()
	defer f.root.mu.Unlock()
	if f.ended || f.root.ended {
		return plan.Fail(ErrTransactionEnded, "", "", "")
	}
	if f.root.borrowed {
		return errBorrowed()
	}
	f.callbacks = append(f.callbacks, deferred{ctx, fn})
	return nil
}

func (f *frame) enter() error {
	r := f.root
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case f.ended || r.ended:
		return plan.Fail(ErrTransactionEnded, "", "", "")
	case f.busy || f.child:
		return plan.Fail(ErrInvalidQuery, "transaction", "", "the transaction is in use by another operation; use it from one goroutine at a time")
	}
	f.busy = true
	return nil
}

func (f *frame) leave() {
	f.root.mu.Lock()
	f.busy = false
	f.root.mu.Unlock()
}

func retryable(code string) bool { return code == stateSerialization || code == stateDeadlock }

// fail maps a driver error and remembers a retryable one: PostgreSQL has
// aborted the whole transaction, so only a new attempt can succeed.
func (f *frame) fail(ctx context.Context, err error) error {
	if retryable(f.st.sqlState(err)) {
		f.root.mu.Lock()
		f.root.retry, f.root.rollbackOnly = true, true
		f.root.mu.Unlock()
	}
	return f.st.fail(ctx, err)
}

// call runs fn, capturing a panic instead of unwinding.
func call(ctx context.Context, fn func(context.Context) error) (panicked bool, p any, err error) {
	defer func() {
		if r := recover(); r != nil {
			panicked, p = true, r
		}
	}()
	return false, nil, fn(ctx)
}

// Transaction runs fn in a transaction bound to the context fn receives:
// statements, models, nested commands reached with Call, events dispatched
// with that context and AfterCommit callbacks all join it. It commits when fn
// returns nil and rolls back when fn fails or panics, re-raising the panic.
//
// Called with the context of another transaction, it opens a savepoint: a
// failure rolls back to it and is returned to the caller, which may handle
// it; the outer transaction continues. If the savepoint cannot be cleaned up,
// the outer transaction can no longer commit.
//
// Use one transaction from one goroutine at a time; a concurrent operation
// fails instead of interleaving. Use Outside for work that must not join it.
func Transaction(ctx context.Context, fn func(txctx context.Context) error, opts ...TxOption) error {
	if fn == nil {
		return plan.Fail(ErrInvalidQuery, "transaction", "", "nil callback")
	}
	o, err := parseOptions(opts)
	if err != nil {
		return err
	}
	st, parent, err := resolve(ctx)
	if err != nil {
		return err
	}
	if parent != nil {
		if len(opts) > 0 {
			return plan.Fail(ErrInvalidQuery, "transaction", "", "a nested transaction cannot set Attempts or Isolation")
		}
		return parent.savepoint(ctx, fn)
	}
	for attempt := 1; ; attempt++ {
		retry, err := st.attempt(ctx, fn, o)
		if err == nil || !retry || attempt >= o.attempts {
			return err
		}
		if werr := retryWait(ctx, attempt); werr != nil {
			return err
		}
	}
}

// retryWait sleeps before attempt+1: capped exponential backoff with full jitter.
var retryWait = func(ctx context.Context, attempt int) error {
	d := min(10*time.Millisecond<<min(attempt-1, 10), time.Second)
	t := time.NewTimer(rand.N(d) + time.Millisecond) //nolint:gosec // G404: retry jitter, not a secret
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// attempt runs one outer attempt and reports whether a new one may succeed.
func (st *state) attempt(ctx context.Context, fn func(context.Context) error, o txOptions) (bool, error) {
	// The transaction lives as long as its context: an observer's may end sooner.
	_, beginning := st.reporter.Start(ctx, "begin")
	tx, err := st.poolFor(ctx).BeginTx(ctx, &sql.TxOptions{Isolation: o.iso})
	if err != nil {
		// Nothing ran: a retryable failure here, such as SQLite's BEGIN
		// IMMEDIATE timing out on the write lock, may succeed later.
		retry := retryable(st.sqlState(err)) && ctx.Err() == nil
		err = st.fail(ctx, err)
		beginning.End(ctx, err)
		return retry, err
	}
	// Does nothing once the transaction ended. The query listener may panic.
	defer func() { _ = tx.Rollback() }()
	beginning.End(ctx, nil)
	r := &root{tx: tx}
	f := &frame{st: st, root: r}
	panicked, p, err := call(commit.With(ctx, f), fn)
	r.mu.Lock()
	f.ended, r.ended = true, true
	rollbackOnly, retry := r.rollbackOnly, r.retry
	r.mu.Unlock()
	if panicked {
		_ = st.rollback(ctx, tx)
		panic(p)
	}
	if err == nil && rollbackOnly {
		err = plan.Fail(ErrTransactionEnded, "transaction", "", "the transaction was aborted and rolled back")
	}
	if err == nil && ctx.Err() != nil {
		err = plan.Wrap(nil, "operation canceled", "", ctx.Err())
	}
	if err != nil {
		if rerr := st.rollback(ctx, tx); rerr != nil {
			err = errors.Join(err, rerr)
		}
		return retry && ctx.Err() == nil, err
	}
	_, committing := st.reporter.Start(ctx, "commit")
	if err := tx.Commit(); err != nil {
		// Only a serialization failure reported by COMMIT is a confirmed
		// rollback; any other failure leaves the outcome unknown.
		retry := retryable(st.sqlState(err)) && ctx.Err() == nil
		err = st.fail(ctx, err)
		committing.End(ctx, err)
		return retry, err
	}
	// Deferred, so that it also runs when the query listener panics.
	defer st.afterCommit(f.callbacks) //nolint:contextcheck // each callback derives its context from the one it was registered with
	committing.End(ctx, nil)
	return false, nil
}

// rollback rolls tx back. When ctx ended, database/sql already did or is about to,
// and there is no statement to report.
func (st *state) rollback(ctx context.Context, tx *sql.Tx) error {
	var running plan.Statement
	if ctx.Err() == nil {
		_, running = st.reporter.Start(ctx, "rollback")
	}
	err := tx.Rollback()
	switch {
	case errors.Is(err, sql.ErrTxDone):
		err = nil
	case err != nil:
		err = st.fail(ctx, err)
	}
	running.End(ctx, err)
	return err
}

// afterCommitTimeout bounds the after-commit work of one transaction.
const afterCommitTimeout = 30 * time.Second

// afterCommit runs the callbacks once, in registration order, outside the
// transaction and under a fresh deadline, since the request may be canceled
// by now. Each callback keeps the values of the context it was registered
// with. Failures and panics are reported; the commit stands.
func (st *state) afterCommit(cbs []deferred) {
	if len(cbs) == 0 {
		return
	}
	deadline := time.Now().Add(afterCommitTimeout)
	for _, cb := range cbs {
		func() {
			post, cancel := context.WithDeadline(Outside(context.WithoutCancel(cb.ctx)), deadline)
			// AfterCommitError gets post while it is still live, under the
			// same overall deadline.
			defer cancel()
			panicked, p, err := call(post, cb.fn)
			if panicked {
				err = fmt.Errorf("db: after-commit callback panicked: %v", p)
			}
			if err != nil {
				st.reportError(post, err)
			}
		}()
	}
}

// exec runs a savepoint statement on the connection of f. fail maps its error.
func (f *frame) exec(ctx context.Context, query string, fail func(context.Context, error) error) error {
	opctx, running := f.st.reporter.Start(ctx, query)
	_, err := f.root.tx.ExecContext(opctx, query)
	if err != nil {
		err = fail(ctx, err)
	}
	running.End(ctx, err)
	return err
}

// savepoint runs fn in a savepoint of f.
func (f *frame) savepoint(ctx context.Context, fn func(context.Context) error) error {
	if err := f.enter(); err != nil {
		return err
	}
	defer f.leave()
	r := f.root
	r.mu.Lock()
	r.seq++
	name := "origo_sp_" + strconv.Itoa(r.seq)
	r.mu.Unlock()
	if err := f.exec(ctx, "SAVEPOINT "+name, f.fail); err != nil {
		return err
	}
	child := &frame{st: f.st, root: r}
	r.mu.Lock()
	f.busy, f.child = false, true
	r.mu.Unlock()

	panicked, p, err := call(commit.With(ctx, child), fn)

	r.mu.Lock()
	child.ended, f.child, f.busy = true, false, true
	r.mu.Unlock()
	if panicked || err != nil {
		rerr := f.exec(ctx, "ROLLBACK TO SAVEPOINT "+name, f.st.fail)
		if rerr == nil {
			rerr = f.exec(ctx, "RELEASE SAVEPOINT "+name, f.st.fail)
		}
		if rerr != nil {
			r.mu.Lock()
			r.rollbackOnly = true
			r.mu.Unlock()
		}
		if panicked {
			panic(p)
		}
		return err
	}
	if err := f.exec(ctx, "RELEASE SAVEPOINT "+name, f.fail); err != nil {
		r.mu.Lock()
		r.rollbackOnly = true
		r.mu.Unlock()
		return err
	}
	r.mu.Lock()
	f.callbacks = append(f.callbacks, child.callbacks...)
	r.mu.Unlock()
	return nil
}

// AfterCommit runs fn once the outermost transaction of ctx commits, outside
// it, with a context that keeps ctx's values but not its cancellation. It is
// dropped when the transaction, or the savepoint it was registered in, rolls
// back. fn's error goes to Config.AfterCommitError, since the commit already
// happened. Outside a transaction fn runs now and its error is returned.
//
// After-commit work is lost if the process dies; work that must not be lost
// needs a queue that writes in the same transaction.
func AfterCommit(ctx context.Context, fn func(postctx context.Context) error) error {
	if fn == nil {
		return plan.Fail(ErrInvalidQuery, "transaction", "", "nil callback")
	}
	if ctx == nil {
		return plan.Fail(ErrInvalidQuery, "transaction", "", "nil context")
	}
	if b := commit.From(ctx); b != nil {
		return b.Defer(ctx, fn)
	}
	return fn(ctx)
}

// Outside returns ctx without its transaction: statements run on the pool and
// events are delivered at once. Writes there commit independently, and need a
// free connection of the pool besides the one the transaction holds. On SQLite,
// which has one writer at a time, a write there waits for the transaction of
// ctx and fails with SQLSTATE 40001: use AfterCommit.
func Outside(ctx context.Context) context.Context { return commit.With(ctx, nil) }

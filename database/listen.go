package db

import (
	"context"
	"errors"
	"log/slog"

	"github.com/go-origo/origo/database/internal/plan"
)

// ExecutedQuery is a statement that completed without an error, as a Listener
// gets it. Its SQL has placeholders: bound values are left out, since they can be
// personal data or secrets.
type ExecutedQuery = plan.ExecutedQuery

// Listener runs after each statement that completed without an error, before the
// call that ran it returns, or once the rows of a query closed: keep it fast. It
// also gets the begin, commit, rollback and savepoints of transactions. Use it to
// report slow queries:
//
//	c.QueryListener = func(ctx context.Context, q db.ExecutedQuery) {
//		if q.Duration > 500*time.Millisecond {
//			slog.WarnContext(ctx, "slow query", "sql", q.SQL, "duration", q.Duration)
//		}
//	}
//
// ctx is that of the statement. A query the listener runs with it is logged but
// does not call the listener again. In a transaction it needs a free connection
// of the pool when it runs after the begin, and it fails after a savepoint starts
// or ends. A panic in a listener is a panic of the call that ran the statement.
type Listener func(ctx context.Context, q ExecutedQuery)

// logQuery writes the debug line of a statement.
func logQuery(ctx context.Context, q ExecutedQuery, err error) {
	args := []any{"sql", q.SQL, "duration_ms", float64(q.Duration.Microseconds()) / 1000, "dialect", q.Dialect.String()}
	if err != nil {
		args = append(args, "error", errorClass(err))
	}
	slog.DebugContext(ctx, "query", args...)
}

// errorClass names what kind of error err is, without its message.
func errorClass(err error) string {
	if e, ok := errors.AsType[*Error](err); ok {
		switch {
		case e.SQLState != "":
			return "SQLSTATE " + e.SQLState
		case e.Kind != nil:
			return e.Kind.Error()
		}
	}
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	}
	return "database error"
}

package db

import (
	"context"
	"errors"
	"log/slog"

	"github.com/go-origo/origo/database/internal/plan"
)

// ExecutedQuery is a statement that ended, as a Listener gets it: ErrorClass tells one
// that failed. Its SQL has placeholders: bound values are left out, since they can be
// personal data or secrets.
type ExecutedQuery = plan.ExecutedQuery

// Listener runs after each statement, before the call that ran it returns, or once the
// rows of a query closed: keep it fast. It also gets the begin, commit, rollback and
// savepoints of transactions, and the statements that failed, such as a slow one that
// the timeout of its command cut off. Use it to report slow queries:
//
//	c.QueryListener = func(ctx context.Context, q db.ExecutedQuery) {
//		if q.Duration > 500*time.Millisecond {
//			slog.WarnContext(ctx, "slow query", "sql", q.SQL, "duration", q.Duration, "error", q.ErrorClass)
//		}
//	}
//
// Do not query the app's database in a listener: log, or hand q to a goroutine.
// After the begin, the transaction already holds a connection, so a query of the
// listener waits for another one, without end when every connection of the pool
// waits like that. On SQLite, one that writes waits for the lock of that
// transaction until the busy timeout, and fails.
//
// ctx is that of the statement, and may have ended. A query that runs with it does not call the
// listener again. A panic in a listener is a panic of the call that ran the statement.
type Listener func(ctx context.Context, q ExecutedQuery)

// logQuery writes the debug line of a statement.
func logQuery(ctx context.Context, q ExecutedQuery) {
	args := []any{"sql", q.SQL, "duration_ms", float64(q.Duration.Microseconds()) / 1000, "dialect", q.Dialect.String()}
	if q.ErrorClass != "" {
		args = append(args, "error", q.ErrorClass)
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

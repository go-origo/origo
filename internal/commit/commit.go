// Package commit lets core defer work until the database transaction bound to a
// context commits, without core importing the database package. The database
// package binds a Binding; core's Dispatch checks for one.
package commit

import (
	"context"
	"database/sql"
)

// Binding queues work until a transaction commits.
type Binding interface {
	// Defer queues fn to run once after the outermost commit, outside the
	// transaction, with a context derived from ctx, the caller's context.
	// It fails when the transaction has already ended, cannot defer work,
	// or belongs to another app than ctx.
	Defer(ctx context.Context, fn func(context.Context) error) error
}

type key struct{}

// With binds b to ctx. A nil b hides any binding of a parent context.
func With(ctx context.Context, b Binding) context.Context {
	return context.WithValue(ctx, key{}, b)
}

// From returns the binding of ctx, or nil, also for a nil ctx.
func From(ctx context.Context) Binding {
	if ctx == nil {
		return nil
	}
	b, _ := ctx.Value(key{}).(Binding)
	return b
}

// SQL is the database of an app, for a first-party module whose library writes its
// own statements, such as origo/queue.
type SQL struct {
	Pool *sql.DB
	// Tx is the transaction of the context, nil outside one.
	Tx *sql.Tx
	// Foreign reports that the context is in a transaction of another connection.
	Foreign bool
	// Postgres reports the dialect: PostgreSQL, or else SQLite.
	Postgres bool
	// Fail maps an error of the driver to a sanitized one.
	Fail func(ctx context.Context, err error) error
	// Release ends the operation; Tx must not be used afterwards.
	Release func()
}

// QueryRow runs a query in the transaction, or on the pool outside one.
func (c SQL) QueryRow(ctx context.Context, query string, args ...any) *sql.Row {
	if c.Tx != nil {
		return c.Tx.QueryRowContext(ctx, query, args...)
	}
	return c.Pool.QueryRowContext(ctx, query, args...)
}

// Query is QueryRow for many rows.
func (c SQL) Query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if c.Tx != nil {
		return c.Tx.QueryContext(ctx, query, args...)
	}
	return c.Pool.QueryContext(ctx, query, args...)
}

// Exec is QueryRow for a statement without rows.
func (c SQL) Exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if c.Tx != nil {
		return c.Tx.ExecContext(ctx, query, args...)
	}
	return c.Pool.ExecContext(ctx, query, args...)
}

// AcquireSQL returns the database of the app and connection ctx selects. Package
// database sets it.
var AcquireSQL func(ctx context.Context) (SQL, error)

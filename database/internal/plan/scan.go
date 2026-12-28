package plan

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

// Executor is the subset of *sql.DB and *sql.Tx statements run on.
type Executor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// Session is the executor one operation runs on.
type Session struct {
	Ex   Executor
	InTx bool
	// Dialect is the SQL the connection speaks.
	Dialect Dialect
	// Reporter reports the statements of the connection.
	Reporter *Reporter
	// Fail maps an error from the driver to a sanitized *Error.
	Fail func(ctx context.Context, err error) error
	// Release ends the operation; the session must not be used afterwards.
	Release func()
}

// Acquire resolves the app and the active executor of ctx. Package db sets it.
var Acquire func(ctx context.Context) (Session, error)

// Hooks package db sets for its own subpackages (schema, migrate), which
// reach them only through this internal package.
var (
	// Now reads the clock of the app of ctx.
	Now func(ctx context.Context) time.Time
	// OpenPool opens a new pool on the database of the app of ctx, owned by
	// the caller, with at most maxConns connections.
	OpenPool func(ctx context.Context, maxConns int) (*sql.DB, error)
	// BindTx binds a transaction the caller owns, such as a migration's, to
	// ctx: statements, models and nested db.Transaction (as savepoints) use
	// it, while AfterCommit and event dispatch fail since the owner commits.
	// end invalidates the context and reports whether it was poisoned.
	BindTx func(ctx context.Context, tx *sql.Tx) (txctx context.Context, end func() error, err error)
	// BindDB binds a pool the caller owns to ctx, outside any transaction.
	// AfterCommit and event dispatch fail there, and end invalidates the
	// context.
	BindDB func(ctx context.Context, pool *sql.DB) (dbctx context.Context, end func(), err error)
	// MemoryLock is the migration lock, taken by sending, of the connection
	// of ctx, for an in-memory database, which only its own pools can open.
	MemoryLock func(ctx context.Context) (chan struct{}, error)
	// Target names the database of the app of ctx without credentials.
	Target func(ctx context.Context) (string, error)
)

// acquire returns the session st runs on, and its arguments with the encrypted
// ones as ciphertext.
func acquire(ctx context.Context, st Stmt) (Session, []any, error) {
	args, err := encryptArgs(ctx, st.Args)
	if err != nil {
		return Session{}, nil, err
	}
	s, err := Acquire(ctx)
	if err != nil {
		return Session{}, nil, err
	}
	if st.NeedTx && !s.InTx {
		s.Release()
		return Session{}, nil, Fail(ErrInvalidQuery, "lock", "", "a locking read needs db.Transaction")
	}
	if s.Dialect == SQLite && st.sqlite != nil {
		s.Release()
		return Session{}, nil, st.sqlite
	}
	// The compiler checks PostgreSQL's limit; the session knows the dialect.
	if limit := s.Dialect.MaxParams(); len(st.Args) > limit {
		s.Release()
		return Session{}, nil, Fail(ErrInvalidQuery, "", "", "more than "+strconv.Itoa(limit)+" bind parameters")
	}
	return s, args, nil
}

// Exec runs a statement that returns no rows.
func Exec(ctx context.Context, st Stmt) (_ sql.Result, err error) {
	s, args, err := acquire(ctx, st)
	if err != nil {
		return nil, err
	}
	query := st.Text(s.Dialect)
	opctx, running := s.Reporter.Start(ctx, query)
	defer func() { running.End(ctx, err) }()
	defer s.Release()
	res, err := s.Ex.ExecContext(opctx, query, args...)
	if err != nil {
		return nil, s.Fail(ctx, err)
	}
	return res, nil
}

// Affected runs st and returns the number of rows it changed.
func Affected(ctx context.Context, st Stmt) (_ int64, err error) {
	s, args, err := acquire(ctx, st)
	if err != nil {
		return 0, err
	}
	query := st.Text(s.Dialect)
	opctx, running := s.Reporter.Start(ctx, query)
	defer func() { running.End(ctx, err) }()
	defer s.Release()
	res, err := s.Ex.ExecContext(opctx, query, args...)
	if err != nil {
		return 0, s.Fail(ctx, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, s.Fail(ctx, err)
	}
	return n, nil
}

// RunQuery runs st and passes its rows to f. The rows are closed on every path;
// f's error comes first, then iteration and close errors.
func RunQuery(ctx context.Context, st Stmt, f func(*sql.Rows) error) (err error) {
	s, args, err := acquire(ctx, st)
	if err != nil {
		return err
	}
	query := st.Text(s.Dialect)
	opctx, running := s.Reporter.Start(ctx, query)
	defer func() {
		if errors.Is(err, errStop) {
			running.End(ctx, nil)
		} else {
			running.End(ctx, err)
		}
	}()
	defer s.Release()
	rows, err := s.Ex.QueryContext(opctx, query, args...)
	if err != nil {
		return s.Fail(ctx, err)
	}
	// Closes the rows even when f panics, as a stream consumer may.
	defer rows.Close()
	ferr := f(rows)
	cerr := rows.Close()
	if ferr != nil && !errors.Is(ferr, errStop) {
		// Anything but a library error comes from the driver, through
		// rows.Columns or rows.Err: sanitize and classify it, so a
		// serialization failure there still marks the transaction for retry.
		if _, ok := errors.AsType[*Error](ferr); !ok {
			return s.Fail(ctx, ferr)
		}
		return ferr
	}
	if err := rows.Err(); err != nil {
		return s.Fail(ctx, err)
	}
	if cerr != nil {
		return s.Fail(ctx, cerr)
	}
	return ferr
}

// Select runs st and scans up to max rows (all when 0) into a []T of d.Type.
func Select(ctx context.Context, st Stmt, d *Desc, strict bool, max int) (reflect.Value, error) {
	var out reflect.Value
	err := RunQuery(ctx, st, func(rows *sql.Rows) error {
		var err error
		out, err = ScanAll(ctx, rows, d, strict, max)
		return err
	})
	if err != nil {
		return reflect.Value{}, err
	}
	return out, nil
}

// Count runs q's CountStmt.
func Count(ctx context.Context, q Query) (int64, error) {
	st, err := q.CountStmt()
	if err != nil {
		return 0, err
	}
	var n int64
	err = RunQuery(ctx, st, func(rows *sql.Rows) error { return scanValue(rows, &n) })
	return n, err
}

// Exists runs q's ExistsStmt.
func Exists(ctx context.Context, q Query) (bool, error) {
	st, err := q.ExistsStmt()
	if err != nil {
		return false, err
	}
	var ok bool
	err = RunQuery(ctx, st, func(rows *sql.Rows) error { return scanValue(rows, &ok) })
	return ok, err
}

func scanValue(rows *sql.Rows, dst any) error {
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return Fail(ErrInvalidQuery, "scan", "", "the aggregate returned no row")
	}
	if err := rows.Scan(dst); err != nil {
		return errScan(err)
	}
	return nil
}

// One checks the row count of a First (max 1) or Sole (max 2) result.
func One(rows reflect.Value) error {
	switch rows.Len() {
	case 0:
		return Fail(ErrNotFound, "", "", "")
	case 1:
		return nil
	}
	return Fail(ErrMultipleRows, "", "", "")
}

// target is where one result column goes.
type target struct {
	path      []int
	json      bool
	encrypted bool
}

// plan maps result columns to fields. Every column must map to exactly one
// field; strict also requires every column of the model.
func (d *Desc) plan(cols []string, strict bool) ([]target, error) {
	if d.Scalar {
		if len(cols) != 1 {
			return nil, Fail(ErrInvalidQuery, "scan", "", "a scalar destination needs exactly one result column")
		}
		return []target{{encrypted: d.encrypted}}, nil
	}
	out := make([]target, len(cols))
	seen := make([]bool, len(d.Columns))
	for i, c := range cols {
		j, ok := d.Lookup(c)
		if rel, isCount := strings.CutPrefix(c, "origo_count_"); !ok && isCount {
			if cnt, ok := d.Count(rel); ok {
				out[i] = target{path: cnt.Path}
				continue
			}
		}
		if !ok {
			return nil, &Error{Kind: ErrUnknownColumn, Model: d.Type.String(), Clause: "scan", Name: c, Detail: "the result column has no destination field"}
		}
		if seen[j] {
			return nil, &Error{Kind: ErrInvalidQuery, Model: d.Type.String(), Clause: "scan", Name: c, Detail: "duplicate result column"}
		}
		seen[j] = true
		out[i] = target{path: d.Columns[j].Path, json: d.Columns[j].JSON, encrypted: d.Columns[j].Encrypted}
	}
	if strict {
		for j, ok := range seen {
			if !ok {
				return nil, &Error{Kind: ErrInvalidQuery, Model: d.Type.String(), Clause: "scan", Name: d.Columns[j].Name, Detail: "missing model column"}
			}
		}
	}
	return out, nil
}

// errScan hides the conversion message database/sql builds, which can quote
// the value read. An encrypted column fails with an error of its own, which
// names the column and never the value.
func errScan(err error) error {
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	return Wrap(nil, "cannot scan a result row into its destination", "", err)
}

// ScanAll reads up to max rows (all when max is 0) into a new []T, where T is
// d.Type. The slice is non-nil even when empty. Nothing partial is returned on
// error.
func ScanAll(ctx context.Context, rows *sql.Rows, d *Desc, strict bool, max int) (reflect.Value, error) {
	cols, err := rows.Columns()
	if err != nil {
		return reflect.Value{}, err
	}
	ts, err := d.plan(cols, strict)
	if err != nil {
		return reflect.Value{}, err
	}
	out := reflect.MakeSlice(reflect.SliceOf(d.Type), 0, 0)
	dests := make([]any, len(ts))
	for (max == 0 || out.Len() < max) && rows.Next() {
		out = reflect.Append(out, reflect.Zero(d.Type))
		bind(ctx, out.Index(out.Len()-1), ts, cols, dests)
		if err := rows.Scan(dests...); err != nil {
			return reflect.Value{}, errScan(err)
		}
	}
	clear(dests)
	return out, nil
}

// bind points dests at the fields of row, an addressable value, for the result
// columns cols.
func bind(ctx context.Context, row reflect.Value, ts []target, cols []string, dests []any) {
	for i, t := range ts {
		fv := row
		if len(t.path) > 0 {
			fv = row.FieldByIndex(t.path)
		}
		switch {
		case t.json:
			dests[i] = jsonColumn{fv}
		case t.encrypted:
			dests[i] = encryptedColumn{ctx, fv, cols[i]}
		default:
			dests[i] = fv.Addr().Interface()
		}
	}
}

// errStop ends Stream early without an error.
var errStop = &kind{msg: "stop"}

// Stream runs st and calls yield with each row scanned into a fresh value of
// d.Type, until yield returns false. Rows are closed before it returns.
func Stream(ctx context.Context, st Stmt, d *Desc, strict bool, yield func(reflect.Value) bool) error {
	err := RunQuery(ctx, st, func(rows *sql.Rows) error {
		cols, err := rows.Columns()
		if err != nil {
			return err
		}
		ts, err := d.plan(cols, strict)
		if err != nil {
			return err
		}
		dests := make([]any, len(ts))
		for rows.Next() {
			row := reflect.New(d.Type).Elem()
			bind(ctx, row, ts, cols, dests)
			if err := rows.Scan(dests...); err != nil {
				return errScan(err)
			}
			if !yield(row) {
				return errStop
			}
		}
		return nil
	})
	if errors.Is(err, errStop) {
		return nil
	}
	return err
}

// ScanInto scans the current row into the struct dst points to.
func ScanInto(ctx context.Context, rows *sql.Rows, d *Desc, dst reflect.Value) error {
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	ts, err := d.plan(cols, true)
	if err != nil {
		return err
	}
	dests := make([]any, len(ts))
	bind(ctx, dst, ts, cols, dests)
	if err := rows.Scan(dests...); err != nil {
		return errScan(err)
	}
	return nil
}

// jsonColumn decodes a json column with the same JSON options as every channel.
type jsonColumn struct{ v reflect.Value }

func (j jsonColumn) Scan(src any) error {
	var data []byte
	switch s := src.(type) {
	case nil:
		switch j.v.Kind() {
		case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Interface:
			j.v.SetZero()
			return nil
		}
		return errors.New("NULL into a non-nullable json field")
	case []byte:
		data = s
	case string:
		data = []byte(s)
	default:
		return errors.New("a json column must be text")
	}
	j.v.SetZero()
	return channel.UnmarshalJSON(data, j.v.Addr().Interface())
}

// JSONValue encodes v for a json column.
func JSONValue(v any) (any, error) {
	data, err := channel.MarshalJSON(v)
	if err != nil {
		return nil, Wrap(ErrInvalidQuery, "cannot encode a json column", "", err)
	}
	return string(data), nil
}

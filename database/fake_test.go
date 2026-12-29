package db_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
)

// recorder is an in-process driver that records statements and answers them
// from scripted handlers. It never interprets SQL.
type recorder struct {
	mu       sync.Mutex
	log      []string
	args     [][]any
	openRows int
	conns    int
	// query answers a query; nil returns no rows with column "x".
	query func(sql string, args []driver.Value) ([]string, [][]driver.Value, error)
	// exec answers a statement; nil affects one row.
	exec func(sql string, args []driver.Value) (int64, error)
	// nextErr, when set, fails the iteration of a query after its rows.
	nextErr func(sql string) error
}

type sqlStateErr struct{ code string }

func (e *sqlStateErr) Error() string { return "fake driver error " + e.code + ": secret detail" }

func (r *recorder) record(s string, args []driver.Value) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, s)
	a := make([]any, len(args))
	for i, v := range args {
		a[i] = v
	}
	r.args = append(r.args, a)
}

// statements returns the log.
func (r *recorder) statements() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.log)
}

func (r *recorder) lastArgs() []any {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.args) == 0 {
		return nil
	}
	return r.args[len(r.args)-1]
}

func (r *recorder) Connect(context.Context) (driver.Conn, error) {
	r.mu.Lock()
	r.conns++
	r.mu.Unlock()
	return &fakeConn{r}, nil
}
func (r *recorder) Driver() driver.Driver { return nil }

type fakeConn struct{ r *recorder }

func (c *fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (c *fakeConn) Close() error                        { return nil }
func (c *fakeConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *fakeConn) BeginTx(_ context.Context, o driver.TxOptions) (driver.Tx, error) {
	s := "BEGIN"
	if o.Isolation != 0 {
		s = "BEGIN ISOLATION"
	}
	c.r.record(s, nil)
	return fakeTx{c.r}, nil
}

func (c *fakeConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	vals := values(args)
	c.r.record(q, vals)
	if c.r.exec == nil {
		return driver.RowsAffected(1), nil
	}
	n, err := c.r.exec(q, vals)
	if err != nil {
		return nil, err
	}
	return driver.RowsAffected(n), nil
}

func (c *fakeConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	vals := values(args)
	c.r.record(q, vals)
	cols, rows := []string{"x"}, [][]driver.Value(nil)
	if c.r.query != nil {
		var err error
		if cols, rows, err = c.r.query(q, vals); err != nil {
			return nil, err
		}
	}
	c.r.mu.Lock()
	c.r.openRows++
	c.r.mu.Unlock()
	var nerr error
	if c.r.nextErr != nil {
		nerr = c.r.nextErr(q)
	}
	return &fakeRows{r: c.r, cols: cols, rows: rows, err: nerr}, nil
}

func values(args []driver.NamedValue) []driver.Value {
	out := make([]driver.Value, len(args))
	for i, a := range args {
		out[i] = a.Value
	}
	return out
}

type fakeTx struct{ r *recorder }

func (t fakeTx) Commit() error {
	t.r.record("COMMIT", nil)
	if t.r.exec != nil {
		if _, err := t.r.exec("COMMIT", nil); err != nil {
			return err
		}
	}
	return nil
}

func (t fakeTx) Rollback() error {
	t.r.record("ROLLBACK", nil)
	return nil
}

type fakeRows struct {
	r      *recorder
	cols   []string
	rows   [][]driver.Value
	i      int
	closed bool
	err    error
}

func (r *fakeRows) Columns() []string { return r.cols }
func (r *fakeRows) Close() error {
	if !r.closed {
		r.closed = true
		r.r.mu.Lock()
		r.r.openRows--
		r.r.mu.Unlock()
	}
	return nil
}
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.i >= len(r.rows) {
		if r.err != nil {
			return r.err
		}
		return io.EOF
	}
	copy(dest, r.rows[r.i])
	r.i++
	return nil
}

func fakeDriver(r *recorder) db.Driver {
	return db.Driver{
		Name:    "fake",
		Schemes: []string{"fake"},
		Dialect: db.Postgres,
		Connect: func(url string) (driver.Connector, error) {
			if strings.Contains(url, "bad") {
				return nil, errors.New("cannot parse " + url)
			}
			return r, nil
		},
		SQLState: func(err error) string {
			var e *sqlStateErr
			if errors.As(err, &e) {
				return e.code
			}
			return ""
		},
	}
}

// harness is an app with the fake driver and one command that runs body.
type harness struct {
	t    testing.TB
	app  *core.App
	cmd  *core.Command[core.NoInput, core.NoOutput]
	body func(ctx context.Context) error
	err  error
	rec  *recorder
}

func newHarness(t testing.TB, rec *recorder, configure func(*db.Config)) *harness {
	t.Helper()
	return newHarnessWith(t, rec, origo.Config{}, configure)
}

// newHarnessWith is newHarness on an app with cfg, such as a Clock.
func newHarnessWith(t testing.TB, rec *recorder, cfg origo.Config, configure func(*db.Config)) *harness {
	t.Helper()
	h := &harness{t: t, rec: rec}
	app, err := origo.New(origo.Options[core.App]{
		Config: cfg,
		Env:    origo.NewEnv(map[string]string{"DATABASE_URL": "fake://user:hunter2@host/db"}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[db.Config](cfg)
			c.Drivers = []db.Driver{fakeDriver(rec)}
			c.MaxConnections = 1
			c.MaxIdleConnections = 1
			if configure != nil {
				configure(c)
			}
		},
		Register: func(a *core.App) {
			h.cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				h.err = h.body(ctx)
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	h.app = app
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	return h
}

// run runs body inside a command of the app and returns its error.
func (h *harness) run(body func(ctx context.Context) error) error {
	h.t.Helper()
	h.body = body
	if _, err := h.cmd.Call(h.t.Context(), core.NoInput{}); err != nil {
		h.t.Fatalf("Call: %v", err)
	}
	return h.err
}

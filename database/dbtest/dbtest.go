// Package dbtest gives each test a database schema of its own and records
// the statements its app runs:
//
//	opts, d := dbtest.Isolate(t, bootstrap.Options())
//	app, err := origo.New(opts)
//	...
//	err = d.Setup(func(ctx context.Context) error { // fixtures, not recorded
//		_, err := factory.User.CreateMany(ctx, 3)
//		return err
//	})
//	// exercise the app through any channel, then:
//	if s := d.Stats(); s.Selects != 2 { ... }
//
// Isolate wraps Options.Configure: after the app's own Configure, it points
// each database URL at its own schema through its search_path, creates the
// schemas and drops them with everything in them when the test ends. Migrations
// run in a schema track their versions there too.
//
// On SQLite, which has no schemas, each file URL becomes a new database file,
// named after the schema, in t.TempDir (removed when the test ends), with the
// URL's parameters; an in-memory URL (sqlite://:memory:) already gives each
// app a database of its own and is kept.
//
// The URL comes from the app's configuration, usually DATABASE_URL; with
// none of the default or named URLs the test is skipped. Use a disposable database.
package dbtest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/factory"
)

// DB is the isolated database of one test.
type DB struct {
	// Schema is the name of the schema of the test; on SQLite, of its
	// database file.
	Schema string
	// Schemas maps named connections to their disposable schemas.
	Schemas map[string]string

	t     testing.TB
	mu    sync.Mutex
	stats Stats
	cmd   *core.Command[core.NoInput, core.NoOutput]
	runMu sync.Mutex // serializes Run, which sets body and shares faker
	body  func(context.Context) error
	faker *factory.Faker
}

// Stats counts the statements the app ran since the last Reset.
type Stats struct {
	// Selects counts SELECT and WITH statements.
	Selects int
	// Writes counts INSERT, UPDATE, DELETE and MERGE statements.
	Writes int
	// Transactions counts BEGIN, COMMIT, ROLLBACK, SAVEPOINT and RELEASE.
	Transactions int
	// Other counts the rest, such as DDL.
	Other int
	// Statements lists the SQL of every statement, in order.
	Statements []string
}

// Isolate returns o set up for an isolated schema, and its DB. Call it
// before origo.New. It needs an app type embedding core.Core.
func Isolate[S any](t testing.TB, o origo.Options[S]) (origo.Options[S], *DB) {
	t.Helper()
	d := &DB{
		t:      t,
		Schema: "dbtest_" + strings.ToLower(rand.Text()[:16]),
		faker:  factory.NewFaker(factory.SeedOf(t.Name())),
	}
	configure, routes := o.Configure, o.Register
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		d.configure(origo.Section[db.Config](cfg))
	}
	o.Register = func(s *S) {
		if routes != nil {
			routes(s)
		}
		c := coreOf(s)
		if c == nil {
			t.Fatalf("dbtest: %v does not embed core.Core", reflect.TypeFor[S]())
		}
		d.cmd = c.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			err := d.body(factory.WithFaker(ctx, d.faker))
			return core.NoOutput{}, err
		})
	}
	return o, d
}

// coreOf finds the core.Core[S] that S embeds.
func coreOf[S any](s *S) *core.Core[S] {
	if c, ok := any(s).(*core.Core[S]); ok {
		return c
	}
	v := reflect.ValueOf(s).Elem()
	want := reflect.TypeFor[core.Core[S]]()
	if v.Kind() != reflect.Struct {
		return nil
	}
	for i := range v.NumField() {
		if v.Field(i).Type() == want {
			return v.Field(i).Addr().Interface().(*core.Core[S])
		}
	}
	return nil
}

func (d *DB) configure(c *db.Config) {
	t := d.t
	t.Helper()
	if c.URL == "" && len(c.Connections) == 0 {
		t.Skip("dbtest: no database URL configured")
	}
	isolate := func(raw, schema string) string {
		base, err := url.Parse(raw)
		if err != nil || base.Scheme == "" {
			t.Fatal("dbtest: the database URL is not a URL")
		}
		var drv *db.Driver
		for i := range c.Drivers {
			for _, scheme := range c.Drivers[i].Schemes {
				if scheme == base.Scheme && c.Drivers[i].Connect != nil {
					drv = &c.Drivers[i]
				}
			}
		}
		if drv == nil {
			t.Fatalf("dbtest: no driver accepts the scheme %q", base.Scheme)
		}
		if drv.Dialect == db.SQLite {
			return sqliteFile(t, raw, schema)
		}
		admin, err := drv.Connect(raw)
		if err != nil {
			t.Fatal("dbtest: invalid database URL")
		}
		exec := func(stmt string) error {
			pool := sql.OpenDB(admin)
			defer pool.Close()
			_, err := pool.ExecContext(context.Background(), stmt)
			return err
		}
		if err := exec(`CREATE SCHEMA "` + schema + `"`); err != nil {
			t.Fatalf("dbtest: create schema: %v", err)
		}
		t.Cleanup(func() {
			if err := exec(`DROP SCHEMA IF EXISTS "` + schema + `" CASCADE`); err != nil {
				t.Errorf("dbtest: drop schema %s: %v", schema, err)
			}
		})
		q := base.Query()
		q.Set("search_path", schema)
		base.RawQuery = q.Encode()
		return base.String()
	}
	if c.URL != "" {
		c.URL = isolate(c.URL, d.Schema)
	}
	c.Connections = maps.Clone(c.Connections)
	d.Schemas = make(map[string]string, len(c.Connections))
	for i, name := range slices.Sorted(maps.Keys(c.Connections)) {
		schema := fmt.Sprintf("%s_%d", d.Schema, i)
		d.Schemas[name] = schema
		c.Connections[name] = isolate(c.Connections[name], schema)
	}
	drivers := make([]db.Driver, len(c.Drivers))
	for i, dr := range c.Drivers {
		connect := dr.Connect
		if connect == nil {
			drivers[i] = dr
			continue
		}
		dr.Connect = func(u string) (driver.Connector, error) {
			conn, err := connect(u)
			if err != nil {
				return nil, err
			}
			return &connector{conn, d}, nil
		}
		drivers[i] = dr
	}
	c.Drivers = drivers
}

// sqliteFile returns raw, a sqlite:// URL, on a new file in t.TempDir, or
// raw itself for an in-memory database.
func sqliteFile(t testing.TB, raw, name string) string {
	t.Helper()
	rest, query, _ := strings.Cut(strings.TrimPrefix(raw, "sqlite://"), "?")
	if rest == ":memory:" {
		return raw
	}
	u := "sqlite://" + (&url.URL{Path: filepath.ToSlash(filepath.Join(t.TempDir(), name+".db"))}).EscapedPath()
	if query != "" {
		u += "?" + query
	}
	return u
}

// Run runs fn with a context of the app, as a command would, with the
// Faker of the test for factories. Its statements are recorded. Calls from
// several goroutines run one at a time; fn must not call Run.
func (d *DB) Run(fn func(ctx context.Context) error) error {
	d.t.Helper()
	if d.cmd == nil {
		d.t.Fatal("dbtest: Run before origo.New")
	}
	d.runMu.Lock()
	defer d.runMu.Unlock()
	d.body = fn
	_, err := d.cmd.Call(context.Background(), core.NoInput{})
	return err
}

// Setup runs fn like Run, then resets the statistics, so fixtures do not
// count.
func (d *DB) Setup(fn func(ctx context.Context) error) error {
	d.t.Helper()
	err := d.Run(fn)
	d.Reset()
	return err
}

// Stats returns the statements recorded since the last Reset.
func (d *DB) Stats() Stats {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.stats
	s.Statements = append([]string(nil), s.Statements...)
	return s
}

// Reset clears the statistics.
func (d *DB) Reset() {
	d.mu.Lock()
	d.stats = Stats{}
	d.mu.Unlock()
}

func (d *DB) record(query string) {
	word, _, _ := strings.Cut(strings.TrimLeft(query, " \t\r\n("), " ")
	d.mu.Lock()
	defer d.mu.Unlock()
	switch strings.ToUpper(strings.TrimSpace(word)) {
	case "SELECT", "WITH":
		d.stats.Selects++
	case "INSERT", "UPDATE", "DELETE", "MERGE":
		d.stats.Writes++
	case "BEGIN", "COMMIT", "ROLLBACK", "SAVEPOINT", "RELEASE":
		d.stats.Transactions++
	default:
		d.stats.Other++
	}
	d.stats.Statements = append(d.stats.Statements, query)
}

type connector struct {
	driver.Connector
	d *DB
}

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	inner, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &conn{inner, c.d}, nil
}

// conn records the statements of a driver connection. It forwards every
// optional interface database/sql uses, returning driver.ErrSkip or a
// neutral answer when the wrapped connection lacks one.
type conn struct {
	driver.Conn
	d *DB
}

func (c *conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	b, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("dbtest: the driver connection has no BeginTx")
	}
	c.d.record("BEGIN")
	tx, err := b.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return recordedTx{tx, c.d}, nil
}

// recordedTx counts the COMMIT and ROLLBACK database/sql sends through the
// driver's Tx rather than as statements.
type recordedTx struct {
	driver.Tx
	d *DB
}

func (t recordedTx) Commit() error {
	t.d.record("COMMIT")
	return t.Tx.Commit()
}

func (t recordedTx) Rollback() error {
	t.d.record("ROLLBACK")
	return t.Tx.Rollback()
}

func (c *conn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return p.PrepareContext(ctx, query)
	}
	return c.Prepare(query)
}

func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	c.d.record(query)
	return e.ExecContext(ctx, query, args)
}

func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	c.d.record(query)
	return q.QueryContext(ctx, query, args)
}

func (c *conn) CheckNamedValue(v *driver.NamedValue) error {
	if n, ok := c.Conn.(driver.NamedValueChecker); ok {
		return n.CheckNamedValue(v)
	}
	return driver.ErrSkip
}

func (c *conn) ResetSession(ctx context.Context) error {
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *conn) IsValid() bool {
	if v, ok := c.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c *conn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

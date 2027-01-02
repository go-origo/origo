// Package db is origo's database module: one connection pool per app over
// database/sql, raw SQL, an immutable table query builder with composable
// predicates, and transactions carried in the context so nested commands and
// Call join them.
//
// Importing the package registers the "database" module in every origo app.
// An app that configures nothing keeps it dormant: its database calls return
// ErrNotConfigured. To use it, import a driver in bootstrap:
//
//	import _ "github.com/go-origo/origo/database/postgres"
//
// and set DATABASE_URL (after Options.EnvPrefix) in the environment. The pool
// opens connections lazily and is closed by Core.Close or when origo.Run returns.
//
// Every operation takes the context of a command (or of a function a command
// calls), which selects the app and, inside Transaction, the transaction:
//
//	err := db.Table("posts").Select("id", "title").
//		Where(db.Eq("published", true), db.GT("votes", 100)).
//		OrderBy("id").Get(ctx, &rows)
//
// Values are always bound as parameters. Table, column and alias names are
// checked against [A-Za-z_][A-Za-z0-9_]* (one optional qualifier) and quoted;
// anything else fails with ErrInvalidIdentifier before any SQL runs. Raw SQL
// passed to Exec, Select and SelectOne is trusted developer text: never build it
// from request data, pass values as arguments. Map external sort or filter keys
// to column names through an allowlist before building a query.
package db

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/database/internal/plan"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/commit"
	"github.com/go-origo/origo/internal/drivers"
)

// Dialect identifies the SQL a driver speaks.
type Dialect = plan.Dialect

// Dialects. Both take $n placeholders and double-quoted identifiers.
const (
	// Postgres is PostgreSQL's dialect.
	Postgres = plan.Postgres
	// SQLite is SQLite's dialect, version 3.35 or later. The module adapts
	// what differs: OFFSET without LIMIT, and locking reads, which SQLite
	// lacks and its drivers must make redundant by beginning every
	// transaction IMMEDIATE (with the database's write lock).
	SQLite = plan.SQLite
)

// Driver connects the module to a database. Driver packages, such as
// origo/database/postgres, export one, which importing them adds to Config.Drivers.
type Driver struct {
	// Name appears in diagnostics.
	Name string
	// Schemes are the URL schemes the driver accepts, such as "postgres".
	Schemes []string
	// Dialect selects the SQL the module emits.
	Dialect Dialect
	// Connect returns a connector for url. Its error must not quote url.
	Connect func(url string) (driver.Connector, error)
	// Check, when set, checks url without connecting, so that
	// Module.Validate (and env:check) reports a URL Connect would reject.
	// Its error must not quote url.
	Check func(url string) error
	// SQLState returns the SQLSTATE code of a driver error, or "". A
	// driver of a database without SQLSTATE codes returns the code of the
	// same class, such as 23505 for a unique violation and 40001 for a
	// transaction that must start over.
	SQLState func(err error) string
}

// RegisterDriver adds d to the Config.Drivers of every app of the program, and returns d. A
// driver package calls it, so that importing the package is enough:
//
//	var Driver = db.RegisterDriver(db.Driver{...})
func RegisterDriver(d Driver) Driver {
	return drivers.Register(d, func(c *Config) *[]Driver { return &c.Drivers })
}

// Model is a model registration for Config.Models; model.Of returns one.
type Model = plan.Model

// PoolConfig overrides named connection limits. Nil fields inherit the shared limit.
type PoolConfig struct {
	MaxConnections     *int
	MaxIdleConnections *int
	MaxLifetime        *time.Duration
	MaxIdleTime        *time.Duration
}

// Config configures the database module of one app. Its environment variables,
// relative to the module prefix DATABASE_ (after Options.EnvPrefix), are URL,
// MAX_CONNECTIONS, MAX_IDLE_CONNECTIONS, MAX_LIFETIME, MAX_IDLE_TIME,
// CONNECTIONS and <NAME>_URL for each name CONNECTIONS lists.
type Config struct {
	// URL selects the database and, by its scheme, the driver. Empty keeps the
	// default connection dormant.
	URL string
	// Connections are named databases besides the default one, name to URL,
	// that Connection selects. They share Drivers and the pool limits, each
	// with a pool of its own. A name is lower case letters, digits and _,
	// starting with a letter, at most 32 bytes. DATABASE_CONNECTIONS=a,b
	// adds a and b with the URLs of DATABASE_A_URL and DATABASE_B_URL.
	Connections map[string]string
	// ConnectionPools overrides pool limits for named connections.
	ConnectionPools map[string]PoolConfig
	// Drivers are the drivers the URL may use.
	// Importing the package of one adds it. Append one of the app's own, which
	// replaces an imported one with its name.
	Drivers []Driver
	// MaxConnections bounds open connections. Default 10.
	MaxConnections int
	// MaxIdleConnections bounds idle connections, between 0 and MaxConnections.
	// Default 10, or MaxConnections if lower. The default is resolved after
	// Configure, which reads a negative placeholder until something sets a limit.
	MaxIdleConnections int
	// MaxLifetime closes connections older than this; 0 keeps them. Default 30m.
	MaxLifetime time.Duration
	// MaxIdleTime closes connections idle for longer; 0 keeps them. Default 5m.
	MaxIdleTime time.Duration
	// Models are checked when the app starts, without connecting. Other
	// models are checked on first use with the same rules.
	Models []Model
	// AfterCommitError receives the errors of AfterCommit callbacks and of
	// event deliveries, which run after the commit succeeded. Nil logs and
	// reports them, as origo.Config.Errors says.
	AfterCommitError func(ctx context.Context, err error)
	// MaxPageSize caps the page size Paginate and the other pagination
	// functions accept, at most and by default 1000.
	MaxPageSize int
	// Now is the clock of model timestamps, read once per write. Nil uses the
	// app's clock, core.Now, which is time.Now unless origo.Config.Clock or
	// origotest.FreezeTime sets one.
	Now func() time.Time
	// QueryListener runs after each statement of every connection, a failed one too,
	// for example to report slow ones; see Listener. Nil listens to nothing.
	//
	// While log/slog's default logger has the debug level, each statement is also
	// logged with its SQL and duration, without the bound values:
	// slog.SetLogLoggerLevel(slog.LevelDebug) turns that on, or LOG_LEVEL=debug
	// with origo/log. The statements of cache/database and session/database are among
	// them. Those that origo/queue runs for itself reach neither, nor do the begin,
	// the commit and the version table of database/migrate.
	QueryListener Listener

	emptyURL bool
}

const (
	defaultMaxIdleConnections = 10
	// inheritIdle is MaxIdleConnections until something sets it. A limit an app
	// assigns, 10 included, differs from it, so validate checks that limit as it
	// is. It is not -1, which an app could assign to mean no idle connections.
	inheritIdle = -1 << 30
)

var module = origo.Register(origo.Module[Config, *state]{
	Name: "database",
	Default: Config{
		MaxConnections:     10,
		MaxIdleConnections: inheritIdle,
		MaxLifetime:        30 * time.Minute,
		MaxIdleTime:        5 * time.Minute,
	},
	Env: func(c *Config, env *origo.Env) {
		if v, ok := env.Lookup("URL"); ok {
			c.URL, c.emptyURL = v, v == ""
		}
		c.MaxConnections = env.Int("MAX_CONNECTIONS", c.MaxConnections)
		c.MaxIdleConnections = envIdle(env, "MAX_IDLE_CONNECTIONS", c.MaxIdleConnections)
		c.MaxLifetime = env.Duration("MAX_LIFETIME", c.MaxLifetime)
		c.MaxIdleTime = env.Duration("MAX_IDLE_TIME", c.MaxIdleTime)
		for _, name := range env.List("CONNECTIONS") {
			if c.Connections == nil {
				c.Connections = map[string]string{}
			}
			prefix := strings.ToUpper(name) + "_"
			var p PoolConfig
			var hasPool bool
			if raw, ok := env.Lookup(prefix + "MAX_CONNECTIONS"); ok && raw != "" {
				v := env.Int(prefix+"MAX_CONNECTIONS", c.MaxConnections)
				p.MaxConnections = &v
				hasPool = true
			}
			if raw, ok := env.Lookup(prefix + "MAX_IDLE_CONNECTIONS"); ok && raw != "" {
				v := envIdle(env, prefix+"MAX_IDLE_CONNECTIONS", c.MaxIdleConnections)
				p.MaxIdleConnections = &v
				hasPool = true
			}
			if raw, ok := env.Lookup(prefix + "MAX_LIFETIME"); ok && raw != "" {
				v := env.Duration(prefix+"MAX_LIFETIME", c.MaxLifetime)
				p.MaxLifetime = &v
				hasPool = true
			}
			if raw, ok := env.Lookup(prefix + "MAX_IDLE_TIME"); ok && raw != "" {
				v := env.Duration(prefix+"MAX_IDLE_TIME", c.MaxIdleTime)
				p.MaxIdleTime = &v
				hasPool = true
			}
			if hasPool {
				if c.ConnectionPools == nil {
					c.ConnectionPools = map[string]PoolConfig{}
				}
				c.ConnectionPools[name] = p
			}
			// An invalid name fails in validate.
			c.Connections[name] = env.Require(strings.ToUpper(name) + "_URL")
		}
	},
	Defaults: defaults,
	Validate: validate,
	Start:    start,
	Deploy:   deploy,
	Describe: func(st *state) string {
		// target has no credentials or options.
		out := "not configured"
		if st.pool != nil {
			out = st.driver.Name + ", " + st.target
		}
		for _, name := range slices.Sorted(maps.Keys(st.named)) {
			n := st.named[name]
			out += "; " + name + ": " + n.driver.Name + ", " + n.target
		}
		return out
	},
	Stop: func(_ context.Context, st *state) error { return st.close() },
})

// state is the module state of one app, which is its default connection, or
// of one of its named connections.
type state struct {
	// app is the default connection, which holds the named ones; it is the
	// state itself for the default connection.
	app    *state
	named  map[string]*state
	pool   *sql.DB // nil when dormant
	conn   driver.Connector
	driver Driver
	// reporter reports the statements; open sets its dialect.
	reporter plan.Reporter
	// maxPage caps the page size of pagination.
	maxPage int
	now     func() time.Time
	report  func(context.Context, error)
	closed  atomic.Bool
	// memoryLock is the migration lock of an in-memory database.
	memoryLock chan struct{}
	// target names the database without credentials or options.
	target string
}

// close closes the pools of the app's connections.
func (st *state) close() error {
	var errs []error
	for _, s := range append([]*state{st}, slices.Collect(maps.Values(st.named))...) {
		if s.pool == nil {
			continue
		}
		s.closed.Store(true)
		// ponytail: sql.DB.Close takes no context; it waits for in-use
		// connections to be returned, so Close after work has drained.
		errs = append(errs, s.pool.Close())
	}
	return errors.Join(errs...)
}

// redact returns scheme://host/path of rawURL, without user, password,
// query or fragment, which can all carry secrets. Everything up to the last @
// goes before parsing: a password with an unescaped / or ? would otherwise
// end the authority early and be read as host, port or path.
func redact(rawURL string) string {
	if rest, ok := strings.CutPrefix(rawURL, "sqlite://"); ok {
		// A file path or :memory:, which url.Parse reads as a bad port.
		rest, _, _ = strings.Cut(rest, "?")
		rest, _, _ = strings.Cut(rest, "#")
		return "sqlite://" + rest
	}
	if scheme, rest, ok := strings.Cut(rawURL, "://"); ok {
		if i := strings.LastIndexByte(rest, '@'); i >= 0 {
			rawURL = scheme + "://" + rest[i+1:]
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		scheme, _, _ := strings.Cut(rawURL, "://")
		return scheme + "://(unparsable)"
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}

// validate checks cfg without connecting: Models, pool limits, page size and
// the driver the URL selects. Its errors never quote the URL.
func validate(cfg Config) error {
	var errs []error
	for i, m := range cfg.Models {
		if m.Type() == nil {
			errs = append(errs, fmt.Errorf("entry %d of Models: use model.Of", i))
			continue
		}
		if _, err := plan.DescribeModel(m.Type()); err != nil {
			errs = append(errs, err)
		}
	}
	switch {
	case cfg.MaxConnections < 1:
		errs = append(errs, errors.New("MaxConnections must be at least 1"))
	case cfg.MaxIdleConnections < 0 || cfg.MaxIdleConnections > cfg.MaxConnections:
		errs = append(errs, errors.New("MaxIdleConnections must be between 0 and MaxConnections"))
	}
	if cfg.MaxLifetime < 0 || cfg.MaxIdleTime < 0 {
		errs = append(errs, errors.New("MaxLifetime and MaxIdleTime cannot be negative"))
	}
	if cfg.MaxPageSize < 0 || cfg.MaxPageSize > MaxPageSize {
		errs = append(errs, fmt.Errorf("MaxPageSize must be between 1 and %d", MaxPageSize))
	}
	switch {
	case cfg.emptyURL && cfg.URL == "":
		errs = append(errs, errors.New("the URL variable is set but empty"))
	case cfg.URL != "":
		if err := checkURL(cfg.URL, cfg.Drivers); err != nil {
			errs = append(errs, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.ConnectionPools)) {
		if _, ok := cfg.Connections[name]; !ok {
			errs = append(errs, fmt.Errorf("pool for unknown connection %s", plan.Quote(name)))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Connections)) {
		p := effectivePool(cfg, name)
		if p.MaxConnections < 1 || p.MaxIdleConnections < 0 || p.MaxIdleConnections > p.MaxConnections || p.MaxLifetime < 0 || p.MaxIdleTime < 0 {
			errs = append(errs, fmt.Errorf("connection %s: invalid pool limits", plan.Quote(name)))
		}
		switch u := cfg.Connections[name]; {
		case !validName(name):
			errs = append(errs, fmt.Errorf("connection name %s must be lower case letters, digits and _, starting with a letter, at most 32 bytes", plan.Quote(name)))
		case u == "":
			errs = append(errs, fmt.Errorf("connection %s has no URL", name))
		default:
			if err := checkURL(u, cfg.Drivers); err != nil {
				errs = append(errs, fmt.Errorf("connection %s: %w", name, err))
			}
		}
	}
	return errors.Join(errs...)
}

// checkURL picks the driver of rawURL and lets it check the URL, without
// connecting. The driver error is dropped, since it can quote the URL.
func checkURL(rawURL string, from []Driver) error {
	drv, err := pick(rawURL, from)
	if err != nil {
		return err
	}
	if drv.Check != nil && drv.Check(rawURL) != nil {
		return fmt.Errorf("invalid URL for driver %s", drv.Name)
	}
	return nil
}

// defaults resolves the idle limits that nothing set.
func defaults(c *Config, _ origo.AppConfig) {
	// Configure may have given a named pool the shared limit, or its
	// address, while it was unresolved: such a pool inherits.
	c.ConnectionPools = maps.Clone(c.ConnectionPools)
	for name, p := range c.ConnectionPools {
		if p.MaxIdleConnections != nil && *p.MaxIdleConnections == inheritIdle {
			p.MaxIdleConnections = nil
			c.ConnectionPools[name] = p
		}
	}
	if c.MaxIdleConnections != inheritIdle {
		return
	}
	c.MaxIdleConnections = defaultMaxIdleConnections
	// validate reports a MaxConnections below 1.
	if c.MaxConnections > 0 {
		c.MaxIdleConnections = min(defaultMaxIdleConnections, c.MaxConnections)
	}
}

// envIdle reads an idle limit. A negative one becomes -1, so that validate
// rejects it even when it is inheritIdle.
func envIdle(env *origo.Env, name string, fallback int) int {
	if raw, ok := env.Lookup(name); !ok || raw == "" {
		return fallback
	}
	return max(env.Int(name, -1), -1)
}

func effectivePool(cfg Config, name string) Config {
	p := cfg.ConnectionPools[name]
	if p.MaxConnections != nil {
		cfg.MaxConnections = *p.MaxConnections
	}
	if p.MaxIdleConnections != nil {
		cfg.MaxIdleConnections = *p.MaxIdleConnections
	} else {
		cfg.MaxIdleConnections = min(cfg.MaxIdleConnections, cfg.MaxConnections)
	}
	if p.MaxLifetime != nil {
		cfg.MaxLifetime = *p.MaxLifetime
	}
	if p.MaxIdleTime != nil {
		cfg.MaxIdleTime = *p.MaxIdleTime
	}
	return cfg
}

func validName(name string) bool {
	return name != "" && len(name) <= 32 && name[0] >= 'a' && name[0] <= 'z' &&
		strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

// start opens the pool of a configuration validate accepted; it checks again,
// since a test may call it directly.
func start(cfg Config) (*state, error) {
	if err := validate(cfg); err != nil {
		return nil, err
	}
	st := &state{reporter: newReporter("default", cfg), report: cfg.AfterCommitError, maxPage: cmp.Or(cfg.MaxPageSize, MaxPageSize), now: cfg.Now, memoryLock: make(chan struct{}, 1)}
	st.app = st
	if err := st.open(cfg, cfg.URL); err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Connections)) {
		n := &state{app: st, reporter: newReporter(name, cfg), report: st.report, maxPage: st.maxPage, now: st.now, memoryLock: make(chan struct{}, 1)}
		if err := n.open(effectivePool(cfg, name), cfg.Connections[name]); err != nil {
			_ = st.close()
			return nil, fmt.Errorf("connection %s: %w", name, err)
		}
		if st.named == nil {
			st.named = map[string]*state{}
		}
		st.named[name] = n
	}
	return st, nil
}

func newReporter(connection string, cfg Config) plan.Reporter {
	return plan.Reporter{Connection: connection, Listener: cfg.QueryListener, Class: errorClass, Log: logQuery}
}

// open opens the pool of rawURL, which connects lazily, and leaves st
// dormant when rawURL is empty.
func (st *state) open(cfg Config, rawURL string) error {
	if rawURL == "" {
		return nil
	}
	drv, err := pick(rawURL, cfg.Drivers)
	if err != nil {
		return err
	}
	conn, err := drv.Connect(rawURL)
	if err != nil {
		// The driver error can quote the URL, so it is dropped.
		return fmt.Errorf("invalid URL for driver %s", drv.Name)
	}
	st.driver, st.conn, st.target = *drv, conn, redact(rawURL)
	st.reporter.Dialect = drv.Dialect
	st.pool = sql.OpenDB(conn)
	st.pool.SetMaxOpenConns(cfg.MaxConnections)
	st.pool.SetMaxIdleConns(cfg.MaxIdleConnections)
	st.pool.SetConnMaxLifetime(cfg.MaxLifetime)
	st.pool.SetConnMaxIdleTime(cfg.MaxIdleTime)
	return nil
}

// connKey selects a named connection in a context.
type connKey struct{}

// Connection returns ctx with its statements, table and model queries,
// transactions, migrations and Ping directed to the named connection of
// Config.Connections; "" selects the default one. An unknown name fails
// each of them with ErrUnknownConnection.
//
// A context carries at most one transaction. Inside a transaction of
// another connection, statements run on the pool of the named one and
// Transaction starts a transaction there, independent of the first: each
// commits or rolls back on its own. AfterCommit and event dispatch wait for
// the transaction of the context, the innermost one.
func Connection(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, connKey{}, name)
}

// pick returns the one driver accepting the scheme of url.
func pick(rawURL string, from []Driver) (*Driver, error) {
	scheme, _, ok := strings.Cut(rawURL, "://")
	if !ok || scheme == "" || len(scheme) > 32 || strings.Trim(scheme, "abcdefghijklmnopqrstuvwxyz0123456789+.-") != "" {
		return nil, errors.New("the URL has no valid scheme")
	}
	var found *Driver
	for i := range from {
		d := &from[i]
		for _, s := range d.Schemes {
			if s != scheme {
				continue
			}
			if found != nil && found != d {
				return nil, fmt.Errorf("drivers %s and %s both accept URL scheme %q", found.Name, d.Name, scheme)
			}
			found = d
		}
	}
	switch {
	case found == nil:
		return nil, fmt.Errorf("no driver accepts the URL scheme %q: %s", scheme, drivers.Import("database", strings.TrimSuffix(scheme, "ql"), "postgres", "sqlite"))
	case found.Connect == nil:
		return nil, fmt.Errorf("driver %s has no Connect", found.Name)
	case !found.Dialect.Known():
		return nil, fmt.Errorf("driver %s: %w: dialect", found.Name, ErrUnsupported)
	}
	return found, nil
}

// resolve returns the app state of ctx and its active transaction frame.
func resolve(ctx context.Context) (*state, *frame, error) {
	if ctx == nil {
		return nil, nil, plan.Fail(ErrNotConfigured, "", "", "nil context")
	}
	app, err := module.From(ctx)
	if err != nil {
		return nil, nil, plan.Fail(ErrNotConfigured, "", "", "ctx is not from a command of an origo app")
	}
	st := app
	if name, _ := ctx.Value(connKey{}).(string); name != "" {
		if st = app.named[name]; st == nil {
			return nil, nil, plan.Fail(ErrUnknownConnection, "", name, "add it to Config.Connections")
		}
	}
	if st.pool == nil {
		return nil, nil, plan.Fail(ErrNotConfigured, "", "", "set DATABASE_URL and import its driver")
	}
	if st.closed.Load() {
		return nil, nil, plan.Fail(ErrClosed, "", "", "")
	}
	f, _ := commit.From(ctx).(*frame)
	if f != nil && f.st.app != app {
		return nil, nil, plan.Fail(ErrTransactionEnded, "", "", "the transaction belongs to another app")
	}
	if f != nil && f.st != st {
		// The transaction is another connection's: run on this one's pool.
		f = nil
	}
	if b, _ := ctx.Value(poolKey{}).(*boundPool); b != nil {
		if b.st.app != app {
			return nil, nil, plan.Fail(ErrTransactionEnded, "", "", "the pool belongs to another app")
		}
		if b.ended.Load() {
			return nil, nil, plan.Fail(ErrTransactionEnded, "", "", "the migration that received the context has returned")
		}
	}
	return st, f, nil
}

// poolKey binds a pool the caller owns, such as a migration's, to a context.
type poolKey struct{}

type boundPool struct {
	st    *state
	pool  *sql.DB
	ended atomic.Bool
}

// Defer implements commit.Binding for a borrowed pool: there is no commit to
// wait for, and running the work now would dispatch early. A ctx of another
// app fails as in frame.Defer.
func (b *boundPool) Defer(ctx context.Context, _ func(context.Context) error) error {
	if st, err := module.From(ctx); err != nil || st != b.st.app {
		return plan.Fail(ErrTransactionEnded, "", "", "the pool belongs to another app")
	}
	if b.ended.Load() {
		return plan.Fail(ErrTransactionEnded, "", "", "the migration that received the context has returned")
	}
	return errBorrowed()
}

// poolFor returns the pool statements of ctx use outside a transaction.
func (st *state) poolFor(ctx context.Context) *sql.DB {
	if b, _ := ctx.Value(poolKey{}).(*boundPool); b != nil && b.st == st {
		return b.pool
	}
	return st.pool
}

func init() {
	plan.Now = func(ctx context.Context) time.Time {
		if st, err := module.From(ctx); err == nil && st.now != nil {
			return st.now()
		}
		return core.Now(ctx)
	}
	plan.Acquire = acquire
	commit.AcquireSQL = acquireSQL
	plan.DialectOf = func(ctx context.Context) Dialect {
		if st, _, err := resolve(ctx); err == nil {
			return st.driver.Dialect
		}
		return Postgres
	}
	plan.OpenPool = openPool
	plan.MemoryLock = func(ctx context.Context) (chan struct{}, error) {
		st, _, err := resolve(ctx)
		if err != nil {
			return nil, err
		}
		return st.memoryLock, nil
	}
	plan.BindTx = bindTx
	plan.BindDB = bindDB
	plan.Target = func(ctx context.Context) (string, error) {
		st, _, err := resolve(ctx)
		if err != nil {
			return "", err
		}
		return st.target, nil
	}
}

func openPool(ctx context.Context, maxConns int) (*sql.DB, error) {
	st, _, err := resolve(ctx)
	if err != nil {
		return nil, err
	}
	p := sql.OpenDB(st.conn)
	p.SetMaxOpenConns(maxConns)
	p.SetMaxIdleConns(maxConns)
	return p, nil
}

func bindDB(ctx context.Context, pool *sql.DB) (context.Context, func(), error) {
	st, _, err := resolve(ctx)
	if err != nil {
		return nil, nil, err
	}
	b := &boundPool{st: st, pool: pool}
	return context.WithValue(commit.With(ctx, b), poolKey{}, b), func() { b.ended.Store(true) }, nil
}

func bindTx(ctx context.Context, tx *sql.Tx) (context.Context, func() error, error) {
	st, f, err := resolve(ctx)
	if err != nil {
		return nil, nil, err
	}
	if f != nil {
		return nil, nil, plan.Fail(ErrInvalidQuery, "transaction", "", "the context already has a transaction")
	}
	r := &root{tx: tx, borrowed: true}
	f = &frame{st: st, root: r}
	end := func() error {
		r.mu.Lock()
		defer r.mu.Unlock()
		f.ended, r.ended = true, true
		if r.rollbackOnly {
			return plan.Fail(ErrTransactionEnded, "transaction", "", "the transaction was aborted and must roll back")
		}
		return nil
	}
	return commit.With(ctx, f), end, nil
}

func noop() {}

func acquire(ctx context.Context) (plan.Session, error) {
	st, f, err := resolve(ctx)
	if err != nil {
		return plan.Session{}, err
	}
	if f == nil {
		return plan.Session{Ex: st.poolFor(ctx), Dialect: st.driver.Dialect, Reporter: &st.reporter, Fail: st.fail, Release: noop}, nil
	}
	if err := f.enter(); err != nil {
		return plan.Session{}, err
	}
	return plan.Session{Ex: f.root.tx, InTx: true, Dialect: st.driver.Dialect, Reporter: &st.reporter, Fail: f.fail, Release: f.leave}, nil
}

// acquireSQL is acquire for modules outside database.
func acquireSQL(ctx context.Context) (commit.SQL, error) {
	st, f, err := resolve(ctx)
	if err != nil {
		return commit.SQL{}, err
	}
	c := commit.SQL{Pool: st.poolFor(ctx), Postgres: st.driver.Dialect == Postgres, Fail: st.fail, Release: noop}
	if f == nil {
		_, c.Foreign = commit.From(ctx).(*frame)
	} else {
		if err := f.enter(); err != nil {
			return commit.SQL{}, err
		}
		c.Tx, c.Fail, c.Release = f.root.tx, f.fail, f.leave
	}
	return c, nil
}

// SQLSTATE classes the module acts on.
const (
	stateSerialization = "40001"
	stateDeadlock      = "40P01"
	stateUnique        = "23505"
	stateExclusion     = "23P01"
)

func (st *state) sqlState(err error) string {
	if st.driver.SQLState == nil {
		return ""
	}
	return st.driver.SQLState(err)
}

// fail maps a driver error. Cancellation stays matchable with errors.Is.
func (st *state) fail(ctx context.Context, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return plan.Wrap(nil, "operation canceled", "", errors.Join(cerr, err))
	}
	if st.closed.Load() && errors.Is(err, sql.ErrConnDone) {
		return plan.Wrap(ErrClosed, "", "", err)
	}
	code := st.sqlState(err)
	var k error
	switch code {
	case stateUnique, stateExclusion:
		k = ErrConflict
	}
	return plan.Wrap(k, "the statement failed", code, err)
}

func (st *state) reportError(ctx context.Context, err error) {
	if st.report != nil {
		st.report(ctx, err)
		return
	}
	core.ReportFailure(channel.Key{}, ctx, "db: after-commit work failed", err)
}

// DialectOf returns the dialect of the connection ctx selects, for code
// whose SQL only one dialect runs, which must fail with ErrUnsupported
// elsewhere.
func DialectOf(ctx context.Context) (Dialect, error) {
	st, _, err := resolve(ctx)
	if err != nil {
		return 0, err
	}
	return st.driver.Dialect, nil
}

// Ping checks that the app's database answers, waiting at most 5 seconds when
// ctx has no deadline. Use it for readiness checks.
func Ping(ctx context.Context) error {
	st, _, err := resolve(ctx)
	if err != nil {
		return err
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	if err := st.poolFor(ctx).PingContext(ctx); err != nil {
		return st.fail(ctx, err)
	}
	return nil
}

// deploy reports a PostgreSQL URL that turns TLS off or leaves it optional,
// and an in-memory SQLite database. It names the setting, never the URL,
// which holds the password.
func deploy(c Config) []string {
	var out []string
	if c.URL == "" && len(c.Connections) == 0 && len(c.Drivers)+len(c.Models) > 0 {
		out = append(out, "DATABASE_URL is not set, but the app has a database driver or models: every query will fail")
	}
	if w := urlWarning("DATABASE_URL", c.URL); w != "" {
		out = append(out, w)
	}
	for _, name := range slices.Sorted(maps.Keys(c.Connections)) {
		if w := urlWarning("DATABASE_"+strings.ToUpper(name)+"_URL", c.Connections[name]); w != "" {
			out = append(out, w)
		}
	}
	return out
}

func urlWarning(variable, rawURL string) string {
	if rest, ok := strings.CutPrefix(rawURL, "sqlite://"); ok {
		// The driver decodes the path, so %3Amemory%3A is in memory too.
		path, _, _ := strings.Cut(rest, "?")
		if p, err := url.PathUnescape(path); err == nil && p == ":memory:" {
			return variable + " is an in-memory SQLite database: its data is lost when the app stops"
		}
		return ""
	}
	return sslWarning(variable, rawURL)
}

func sslWarning(variable, rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || rawURL == "" {
		return ""
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return ""
	}
	switch mode := u.Query().Get("sslmode"); mode {
	case "":
		return variable + " sets no sslmode, which defaults to prefer: connections may go unencrypted; add sslmode=require, verify-ca or verify-full"
	case "disable", "allow", "prefer":
		return variable + " has sslmode=" + mode + ": connections may go unencrypted; use require, verify-ca or verify-full"
	}
	return ""
}

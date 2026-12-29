// Package migrate runs schema migrations and seeders of an origo app on
// Goose, in a module of its own so that Goose stays out of the root module.
//
// Migrations are Go functions in an explicit list, named after the UTC time
// they were written:
//
//	var All = []migrate.Migration{
//		{Name: "2026_12_13_101500_create_posts", Run: createPosts},
//	}
//
// An app sets them, like the other Options, in origo.Options.Configure:
//
//	origo.Section[migrate.Options](cfg).Migrations = migrations.All
//
// The name gives the version Goose records (20261213101500); the list order
// does not matter. A migration runs in a transaction that every db, model
// and schema call on its ctx joins; Goose commits it with the version row,
// so a failure leaves neither. NoTransaction runs it on a plain connection
// instead, for statements such as CREATE INDEX CONCURRENTLY: such a
// migration must be safe to rerun, since a failure can leave part of it
// applied. Shipped migrations are immutable: Goose tracks versions only and
// cannot see an edited body.
//
// db.AfterCommit and event dispatch fail inside a migration, since the
// commit belongs to Goose. Migrations never run by themselves: run them with
// the CLI commands of Register (migrate, migrate:status, db:seed,
// migrate:fresh), which no other channel exposes, or with Up.
//
// On SQLite, Goose uses its sqlite3 dialect and the migration lock is a
// write lock on a file next to the database, named after it with the
// suffix -migrate.lock, which the operating system releases if the runner
// dies; for an in-memory database, which no other process can open, it is
// a lock of the process. FreshSchema is "main", the database itself, which is
// also its default there.
package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/go-origo/origo"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/internal/plan"
)

// Migration is one schema change.
type Migration struct {
	// Name is YYYY_MM_DD_HHMMSS_description, a UTC time and lower snake
	// case words.
	Name string
	// Run applies the change through db, model and schema calls on ctx.
	Run func(ctx context.Context) error
	// NoTransaction runs Run outside a transaction.
	NoTransaction bool
}

// Seeder fills tables with data, such as system rows. Prefer upserts or
// unique constraints so that a seeder can run again.
type Seeder struct {
	Name string
	Run  func(ctx context.Context) error
}

// Options configures the commands and functions of the package.
type Options struct {
	// Migrations and Seeders are what the commands run. An app that sets one of them in
	// Configure, even to an empty list, has the commands.
	Migrations []Migration
	Seeders    []Seeder
	// Environment names where the app runs, such as "local" or
	// "production". Empty is the environment of the app, APP_ENV. Writes ask to
	// confirm, unless --yes, in "production" and when neither is set.
	Environment string
	// Disposable lists the environments where migrate:fresh may drop
	// FreshSchema. It never runs in an empty or "production" environment. In the
	// commands of an app the default is "local".
	Disposable []string
	// FreshSchema is the one schema migrate:fresh drops and recreates. It is
	// required on PostgreSQL; on SQLite empty means "main", the only one.
	FreshSchema string
	// LockTimeout bounds the wait for the migration lock other runners
	// hold (default 1 minute).
	LockTimeout time.Duration
	// OnFailure receives each failure of Up, Fresh and Seed, and so of the
	// commands, before it is returned, to forward it to an error tracker or
	// metrics. Nil reports nothing beyond the returned error.
	OnFailure func(ctx context.Context, f Failure)
}

// Failure describes a failed Up, Fresh or Seed for Options.OnFailure.
type Failure struct {
	// Op is "migrate", "migrate:fresh" or "db:seed".
	Op string
	// Name is the migration or seeder that failed, or "" when the failure
	// came before or outside any of them, such as the lock.
	Name string
	// Target names the database as scheme://host/path, without credentials.
	Target string
	// Applied are the migrations applied before the failure, which stay.
	Applied []Applied
	// Err is the error returned. Errors of package db never quote values or
	// URLs; those of Run functions are the app's own.
	Err error
}

// report calls OnFailure for a failed op, with a context that outlives a
// cancellation, which may be the failure.
func (o Options) report(ctx context.Context, op, name string, applied []Applied, err error) {
	if err == nil || o.OnFailure == nil {
		return
	}
	target, _ := plan.Target(ctx)
	o.OnFailure(context.WithoutCancel(ctx), Failure{Op: op, Name: name, Target: target, Applied: applied, Err: err})
}

// table is the Goose version table, in the schema of the search path.
const table = "goose_db_version"

type compiled struct {
	version int64
	m       Migration
}

// parseName returns the version of a migration name.
func parseName(name string) (int64, error) {
	const layout = "2006_01_02_150405"
	if len(name) < len(layout)+2 || name[len(layout)] != '_' {
		return 0, fmt.Errorf("migration %q: want YYYY_MM_DD_HHMMSS_description", name)
	}
	stamp, desc := name[:len(layout)], name[len(layout)+1:]
	t, err := time.Parse(layout, stamp)
	if err != nil || t.Format(layout) != stamp {
		return 0, fmt.Errorf("migration %q: invalid UTC time %s", name, stamp)
	}
	if desc[0] < 'a' || desc[0] > 'z' || strings.Trim(desc, "abcdefghijklmnopqrstuvwxyz0123456789_") != "" {
		return 0, fmt.Errorf("migration %q: the description must be lower snake case", name)
	}
	v, err := strconv.ParseInt(strings.ReplaceAll(stamp, "_", ""), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("migration %q: %w", name, err)
	}
	return v, nil
}

// check validates the whole configuration, before any work.
func (o Options) check() ([]compiled, error) {
	var errs []error
	out := make([]compiled, 0, len(o.Migrations))
	versions := map[int64]string{}
	for _, m := range o.Migrations {
		v, err := parseName(m.Name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if prev, ok := versions[v]; ok {
			errs = append(errs, fmt.Errorf("migrations %q and %q share version %d", prev, m.Name, v))
		}
		versions[v] = m.Name
		if m.Run == nil {
			errs = append(errs, fmt.Errorf("migration %q has no Run", m.Name))
		}
		out = append(out, compiled{v, m})
	}
	seeders := map[string]bool{}
	for _, s := range o.Seeders {
		switch {
		case s.Name == "":
			errs = append(errs, errors.New("a seeder has no Name"))
		case seeders[s.Name]:
			errs = append(errs, fmt.Errorf("seeder %q is listed twice", s.Name))
		case s.Run == nil:
			errs = append(errs, fmt.Errorf("seeder %q has no Run", s.Name))
		}
		seeders[s.Name] = true
	}
	if o.LockTimeout < 0 {
		errs = append(errs, errors.New("LockTimeout cannot be negative"))
	}
	if o.FreshSchema != "" {
		if _, err := quote(o.FreshSchema); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	slices.SortFunc(out, func(a, b compiled) int { return int(sign(a.version - b.version)) })
	return out, nil
}

func sign(n int64) int64 {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

func quote(name string) (string, error) {
	var b strings.Builder
	if err := plan.AppendIdent(&b, name); err != nil || strings.Contains(name, ".") {
		return "", fmt.Errorf("invalid schema name %s", plan.Quote(name))
	}
	return b.String(), nil
}

// goMigration adapts m to Goose: its ctx gets the transaction, or the pool,
// Goose runs it on.
func goMigration(c compiled) *goose.Migration {
	run := c.m.Run
	up := &goose.GoFunc{}
	if c.m.NoTransaction {
		up.RunDB = func(ctx context.Context, pool *sql.DB) error {
			ctx, end, err := plan.BindDB(ctx, pool)
			if err != nil {
				return err
			}
			defer end()
			return run(ctx)
		}
	} else {
		up.RunTx = func(ctx context.Context, tx *sql.Tx) (err error) {
			txctx, end, err := plan.BindTx(ctx, tx)
			if err != nil {
				return err
			}
			// end poisons txctx, also when run panics, and reports an
			// aborted savepoint the migration swallowed, which must not
			// commit.
			defer func() {
				if endErr := end(); err == nil {
					err = endErr
				}
			}()
			return run(txctx)
		}
	}
	return goose.NewGoMigration(c.version, up, nil)
}

// provider opens the migration pool and a Goose provider on it; close
// releases both.
func provider(ctx context.Context, o Options, ms []compiled) (*goose.Provider, error) {
	// One connection holds the session lock and runs transactional
	// migrations; the other serves NoTransaction ones and version reads.
	pool, err := plan.OpenPool(ctx, 2)
	if err != nil {
		return nil, err
	}
	timeout := o.LockTimeout
	if timeout == 0 {
		timeout = time.Minute
	}
	dialect, locking := goose.DialectPostgres, goose.ProviderOption(nil)
	if plan.DialectOf(ctx) == db.SQLite {
		dialect, locking = goose.DialectSQLite3, goose.WithLocker(&sqliteLocker{app: ctx, timeout: timeout})
	} else {
		locker, err := lock.NewPostgresSessionLocker(lock.WithLockTimeout(1, uint64(max(timeout/time.Second, 1))))
		if err != nil {
			_ = pool.Close()
			return nil, err
		}
		locking = goose.WithSessionLocker(locker)
	}
	gms := make([]*goose.Migration, len(ms))
	for i, c := range ms {
		gms[i] = goMigration(c)
	}
	p, err := goose.NewProvider(dialect, pool, nil,
		goose.WithDisableGlobalRegistry(true),
		goose.WithGoMigrations(gms...),
		locking,
		goose.WithAllowOutofOrder(false),
	)
	if err != nil {
		// Provider.Close closes the pool, but there is no provider.
		_ = pool.Close()
		return nil, err
	}
	return p, nil
}

// Applied is a migration Up applied.
type Applied struct {
	Version  int64         `json:"version"`
	Name     string        `json:"name"`
	Duration time.Duration `json:"duration"`
}

// Up applies the pending migrations in version order, holding the
// migration lock, and stops at the first failure: the earlier
// ones stay applied. A pending migration older than an applied one fails
// before any work.
func Up(ctx context.Context, o Options) ([]Applied, error) {
	out, failed, err := up(ctx, o)
	o.report(ctx, "migrate", failed, out, err)
	return out, err
}

// up is Up, also returning the name of the migration that failed.
func up(ctx context.Context, o Options) ([]Applied, string, error) {
	ms, err := o.check()
	if err != nil {
		return nil, "", err
	}
	if len(ms) == 0 {
		return nil, "", nil
	}
	p, err := provider(ctx, o, ms)
	if err != nil {
		return nil, "", err
	}
	defer p.Close()
	results, err := p.Up(ctx)
	var partial *goose.PartialError
	if errors.As(err, &partial) {
		results = partial.Applied
	}
	names := map[int64]string{}
	for _, c := range ms {
		names[c.version] = c.m.Name
	}
	var out []Applied
	for _, r := range results {
		if r.Error == nil {
			out = append(out, Applied{r.Source.Version, names[r.Source.Version], r.Duration})
		}
	}
	if err != nil {
		if partial != nil && partial.Failed != nil {
			v := partial.Failed.Source.Version
			return out, names[v], &migrationError{names[v], partial.Err}
		}
		return out, "", err
	}
	return out, "", nil
}

// migrationError is the error of the migration name.
type migrationError struct {
	name string
	err  error
}

func (e *migrationError) Error() string { return "migration " + e.name + " failed: " + e.err.Error() }
func (e *migrationError) Unwrap() error { return e.err }

// State is the state of one version.
type State struct {
	Version int64  `json:"version"`
	Name    string `json:"name,omitempty"`
	// Status is "applied", "pending" or "missing": applied in the database
	// but absent from Options.Migrations.
	Status    string     `json:"status"`
	AppliedAt *time.Time `json:"applied_at,omitempty"`
}

// Status lists the migrations and their state without writing: it creates
// neither the version table nor a lock.
func Status(ctx context.Context, o Options) ([]State, error) {
	ms, err := o.check()
	if err != nil {
		return nil, err
	}
	pool, err := plan.OpenPool(ctx, 1)
	if err != nil {
		return nil, err
	}
	defer pool.Close()
	var exists bool
	query := "SELECT to_regclass($1) IS NOT NULL"
	if plan.DialectOf(ctx) == db.SQLite {
		query = "SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = $1)"
	}
	if err := pool.QueryRowContext(ctx, query, table).Scan(&exists); err != nil {
		return nil, plan.Wrap(nil, "cannot read the migration table", "", err)
	}
	applied := map[int64]*time.Time{}
	var order []int64
	if exists {
		if err := readApplied(ctx, pool, applied, &order); err != nil {
			return nil, plan.Wrap(nil, "cannot read the migration table", "", err)
		}
	}
	out := make([]State, 0, len(ms))
	known := map[int64]bool{}
	for _, c := range ms {
		known[c.version] = true
		s := State{Version: c.version, Name: c.m.Name, Status: "pending"}
		if at, ok := applied[c.version]; ok {
			s.Status, s.AppliedAt = "applied", at
		}
		out = append(out, s)
	}
	for _, v := range order {
		if !known[v] {
			out = append(out, State{Version: v, Status: "missing", AppliedAt: applied[v]})
		}
	}
	slices.SortFunc(out, func(a, b State) int { return int(sign(a.Version - b.Version)) })
	return out, nil
}

// readApplied reads the Goose version table: rows come newest first, and the
// first row of a version is its state.
func readApplied(ctx context.Context, pool *sql.DB, applied map[int64]*time.Time, order *[]int64) error {
	rows, err := pool.QueryContext(ctx, `SELECT version_id, is_applied, tstamp FROM "`+table+`" ORDER BY id DESC`)
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := map[int64]bool{}
	for rows.Next() {
		var v int64
		var ok bool
		var at time.Time
		if err := rows.Scan(&v, &ok, &at); err != nil {
			return err
		}
		if seen[v] || v == 0 {
			continue
		}
		seen[v] = true
		if ok {
			applied[v] = &at
			*order = append(*order, v)
		}
	}
	return rows.Err()
}

// Seed runs the seeders named, or all of them, in their declared order in
// one transaction: a failure leaves none of their writes.
func Seed(ctx context.Context, o Options, names ...string) ([]string, error) {
	done, failed, err := seed(ctx, o, names)
	o.report(ctx, "db:seed", failed, nil, err)
	return done, err
}

// seed is Seed, also returning the name of the seeder that failed.
func seed(ctx context.Context, o Options, names []string) (done []string, failed string, err error) {
	if _, err := o.check(); err != nil {
		return nil, "", err
	}
	run := o.Seeders
	if len(names) > 0 {
		want := map[string]bool{}
		for _, n := range names {
			if !slices.ContainsFunc(o.Seeders, func(s Seeder) bool { return s.Name == n }) {
				return nil, "", fmt.Errorf("unknown seeder %q", n)
			}
			want[n] = true
		}
		run = slices.DeleteFunc(slices.Clone(run), func(s Seeder) bool { return !want[s.Name] })
	}
	done = make([]string, 0, len(run))
	err = db.Transaction(ctx, func(ctx context.Context) error {
		for _, s := range run {
			if err := s.Run(ctx); err != nil {
				failed = s.Name
				return fmt.Errorf("seeder %s failed: %w", s.Name, err)
			}
			done = append(done, s.Name)
		}
		return nil
	})
	if err != nil {
		return nil, failed, err
	}
	return done, "", nil
}

// Fresh drops Options.FreshSchema with everything in it, recreates it and
// applies every migration. It refuses an environment not listed in
// Options.Disposable, and an empty or "production" one in any case.
func Fresh(ctx context.Context, o Options) ([]Applied, error) {
	out, failed, err := fresh(ctx, o)
	o.report(ctx, "migrate:fresh", failed, out, err)
	return out, err
}

func fresh(ctx context.Context, o Options) ([]Applied, string, error) {
	if _, err := o.check(); err != nil {
		return nil, "", err
	}
	if err := o.disposable(ctx); err != nil {
		return nil, "", err
	}
	if plan.DialectOf(ctx) == db.SQLite {
		if o.FreshSchema != "" && o.FreshSchema != "main" {
			return nil, "", fmt.Errorf("%w: on SQLite FreshSchema must be \"main\", the database itself", ErrRefused)
		}
		if err := dropSQLite(ctx); err != nil {
			return nil, "", err
		}
		return up(ctx, o)
	}
	schema, _ := quote(o.FreshSchema)
	if err := freshHoldsEverything(ctx, o.FreshSchema, schema); err != nil {
		return nil, "", err
	}
	if _, err := db.Exec(db.Outside(ctx), "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
		return nil, "", err
	}
	if _, err := db.Exec(db.Outside(ctx), "CREATE SCHEMA "+schema); err != nil {
		return nil, "", err
	}
	return up(ctx, o)
}

// freshHoldsEverything refuses migrate:fresh unless FreshSchema is the
// current schema, where Up creates the version table and unqualified tables,
// and the version table the search path finds is in it. Otherwise the drop
// would leave versions marked applied elsewhere and Up would apply nothing
// to the empty schema.
func freshHoldsEverything(ctx context.Context, name, quoted string) error {
	ctx = db.Outside(ctx)
	// Create it first, so a schema missing after an earlier run still counts
	// as the head of the search path.
	if _, err := db.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+quoted); err != nil {
		return err
	}
	var where struct {
		Current  *string
		Versions *string
	}
	err := db.SelectOne(ctx, &where, `SELECT current_schema() AS current,
		(SELECT n.nspname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE c.oid = to_regclass($1)) AS versions`, table)
	if err != nil {
		return plan.Wrap(nil, "cannot read the search path", "", err)
	}
	switch {
	case where.Current == nil || *where.Current != name:
		return fmt.Errorf("%w: FreshSchema %q must come first in the search_path, where migrations create their tables", ErrRefused, name)
	case where.Versions != nil && *where.Versions != name:
		return fmt.Errorf("%w: %s is in schema %q, outside FreshSchema %q", ErrRefused, table, *where.Versions, name)
	}
	return nil
}

// ErrRefused reports a destructive command the environment forbids.
var ErrRefused = errors.New("migrate: refused")

// environment is Environment, or that of the app of ctx.
func (o Options) environment(ctx context.Context) string {
	if o.Environment != "" {
		return o.Environment
	}
	app, _ := origo.AppOf(ctx)
	return app.Env
}

// production reports whether env is production, as one without a name may be.
func production(env string) bool { return env == "" || strings.EqualFold(env, "production") }

func (o Options) disposable(ctx context.Context) error {
	switch env := o.environment(ctx); {
	case production(env):
		return fmt.Errorf("%w: migrate:fresh never runs in an empty or production environment", ErrRefused)
	case !slices.Contains(o.Disposable, env):
		return fmt.Errorf("%w: environment %q is not in Options.Disposable", ErrRefused, env)
	case o.FreshSchema == "" && plan.DialectOf(ctx) != db.SQLite:
		return fmt.Errorf("%w: set Options.FreshSchema", ErrRefused)
	}
	return nil
}

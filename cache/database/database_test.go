package database_test

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/cache/cachetest"
	"github.com/go-origo/origo/cache/database"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/postgres"
	"github.com/go-origo/origo/database/schema"
)

func TestOpen(t *testing.T) {
	for _, table := range []string{"", "cache", "app.cache", "Cache_2"} {
		if _, err := database.Driver.Open(table); err != nil {
			t.Errorf("Open(%q) = %v", table, err)
		}
	}
	for _, table := range []string{"a.b.c", `x"; DROP TABLE users; --`, "1cache", "a."} {
		_, err := database.Driver.Open(table)
		if invalid := database.Driver.Validate(table); err == nil || strings.Contains(err.Error(), "DROP") || invalid == nil {
			t.Errorf("Open(%q) = %v, Validate = %v, want an error that does not quote it", table, err, invalid)
		}
	}
}

func TestTable(t *testing.T) {
	stmts, err := schema.SQL("cache", database.Table)
	if err != nil {
		t.Fatal(err)
	}
	sql := strings.Join(stmts, ";\n")
	for _, want := range []string{`"key" text`, "UNIQUE", `"value" bytea`, `"expires_at" timestamptz`, "INDEX"} {
		if !strings.Contains(sql, want) {
			t.Errorf("Table SQL lacks %q:\n%s", want, sql)
		}
	}
}

// isolated returns an app that caches in a table of its own dbtest schema, and
// the dbtest DB that runs code inside it. The pool has two connections: one
// for a transaction, one for the cache statements outside it.
func isolated(t *testing.T) *dbtest.DB {
	t.Helper()
	_, d := isolatedApp(t, origo.Options[core.App]{})
	return d
}

// isolatedApp is isolated for the channels, routes and variables of o.
func isolatedApp(t *testing.T, o origo.Options[core.App]) (*core.App, *dbtest.DB) {
	t.Helper()
	dsn := os.Getenv("ORIGO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ORIGO_TEST_POSTGRES_DSN is not set")
	}
	if o.Env == nil {
		o.Env = origo.NewEnv(map[string]string{"CACHE_DRIVER": "database", "CACHE_URL": "cache"})
	}
	o.Env = o.Env.With(map[string]string{"DATABASE_URL": dsn})
	o.Configure = func(cfg *origo.Config, _ *origo.Env) {
		c := origo.Section[db.Config](cfg)
		c.Drivers = []db.Driver{postgres.Driver}
		c.MaxConnections = 2
		origo.Section[cache.Config](cfg).Drivers = []cache.Driver{database.Driver}
	}
	opts, d := dbtest.Isolate(t, o)
	app, err := origo.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	if err := d.Setup(database.CreateTable); err != nil {
		t.Fatal(err)
	}
	return app, d
}

// cron takes its locks outside an invocation, where the store still finds the
// database of the app.
func TestCronOverlapLock(t *testing.T) {
	locks := func(ctx context.Context) int {
		var n int
		if err := db.SelectOne(ctx, &n, `SELECT count(*) FROM cache WHERE key LIKE 'lock:cron:%:overlap'`); err != nil {
			t.Error(err)
		}
		return n
	}
	during := 0
	app, d := isolatedApp(t, origo.Options[core.App]{
		Config: origo.Config{Channels: []core.Channel{cron.New(cron.Config{})}},
		Register: func(a *core.App) {
			a.CRON("@yearly", cron.WithoutOverlapping()).Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				during = locks(ctx)
				return core.NoOutput{}, nil
			})
		},
	})
	if err := cron.Trigger(t.Context(), app, app.Commands()[0]); err != nil {
		t.Fatal(err)
	}
	if err := d.Run(func(ctx context.Context) error {
		if after := locks(ctx); during != 1 || after != 0 {
			t.Errorf("%d locks during the run and %d after it, want 1 and 0", during, after)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// inApp is a store whose calls use the ctx of an app invocation, where the
// database module lives, in place of the test's.
type inApp struct {
	cache.Store
	ctx context.Context
}

//nolint:contextcheck // the database module lives in the app ctx
func (s inApp) Get(_ context.Context, key string) ([]byte, bool, error) {
	return s.Store.Get(s.ctx, key)
}

//nolint:contextcheck // the database module lives in the app ctx
func (s inApp) Put(_ context.Context, key string, value []byte, ttl time.Duration) error {
	return s.Store.Put(s.ctx, key, value, ttl)
}

//nolint:contextcheck // the database module lives in the app ctx
func (s inApp) CompareAndSwap(_ context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	return s.Store.CompareAndSwap(s.ctx, key, old, value, ttl)
}

//nolint:contextcheck // the database module lives in the app ctx
func (s inApp) Increment(_ context.Context, key string, by int64, ttl time.Duration) (int64, error) {
	return s.Store.Increment(s.ctx, key, by, ttl)
}

//nolint:contextcheck // the database module lives in the app ctx
func (s inApp) Forget(_ context.Context, key string) error { return s.Store.Forget(s.ctx, key) }

//nolint:contextcheck // the database module lives in the app ctx
func (s inApp) ForgetIf(_ context.Context, key string, value []byte) (bool, error) {
	return s.Store.ForgetIf(s.ctx, key, value)
}

func TestStore(t *testing.T) {
	d := isolated(t)
	store, err := database.Driver.Open("cache")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Run(func(ctx context.Context) error {
		cachetest.Run(t, func(*testing.T) cache.Store { return inApp{store, ctx} })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A named store on the driver needs no URL: its table is cache.
func TestNamedStore(t *testing.T) {
	_, d := isolatedApp(t, origo.Options[core.App]{Env: origo.NewEnv(map[string]string{"CACHE_STORES": "reports", "CACHE_REPORTS_DRIVER": "database"})})
	if err := d.Run(func(ctx context.Context) error {
		if err := cache.Use("reports").Put(ctx, "2026-12", 7, time.Hour); err != nil {
			t.Fatal(err)
		}
		if v, _, err := cache.Use("reports").Get[int](ctx, "2026-12"); v != 7 || err != nil {
			t.Errorf("Get = %d, %v", v, err)
		}
		if _, ok, err := cache.Get[int](ctx, "2026-12"); ok || err != nil {
			t.Errorf("Get on the default store = %v, %v, want a miss", ok, err)
		}
		var n int
		if err := db.SelectOne(ctx, &n, `SELECT count(*) FROM cache WHERE key = 'value:2026-12'`); err != nil || n != 1 {
			t.Errorf("%d rows, %v, want 1", n, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A key that a client chose never makes a failover leave the database, which would start
// every limit again.
func TestFailoverKeepsTheDatabase(t *testing.T) {
	_, d := isolatedApp(t, origo.Options[core.App]{Env: origo.NewEnv(map[string]string{"CACHE_DRIVER": "failover", "CACHE_FAILOVER": "database,memory"})})
	if err := d.Run(func(ctx context.Context) error {
		limit := cache.Limit{Max: 1, Per: time.Hour}
		if err := cache.Hit(ctx, "login", "ann", limit); err != nil {
			t.Fatal(err)
		}
		var search strings.Builder
		for search.Len() < 12_000 {
			search.WriteString(rand.Text())
		}
		for _, key := range []string{"\x00", "\xff", search.String()} {
			if err := cache.Hit(ctx, "login", key, limit); err != nil {
				t.Errorf("Hit(%.20q) = %v", key, err)
			}
			if _, err := cache.Remember(ctx, "search:"+key, time.Hour, func(context.Context) (int, error) { return 1, nil }); err != nil {
				t.Errorf("Remember(%.20q) = %v", key, err)
			}
			if _, ok, err := cache.Use("memory").Get[int](ctx, "search:"+key); ok || err != nil {
				t.Errorf("Get(%.20q) in the fallback store = %v, %v, want a miss", key, ok, err)
			}
		}
		if err := cache.Hit(ctx, "login", "ann", limit); !errors.As(err, new(cache.TooManyAttempts)) {
			t.Errorf("Hit = %v, want the limit still used up", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A rollback of the command's transaction keeps the locks it took, the calls its
// limits counted and the values it stored.
func TestRollbackKeepsLocksAndLimits(t *testing.T) {
	d := isolated(t)
	errRollback := errors.New("roll back")
	limit := cache.Limit{Max: 1, Per: time.Hour}
	if err := d.Run(func(ctx context.Context) error {
		err := db.Transaction(ctx, func(tx context.Context) error {
			if _, err := db.Exec(tx, `CREATE TABLE rolled_back (id bigint)`); err != nil {
				return err
			}
			if lock, err := cache.Lock(tx, "import", time.Hour); lock == nil || err != nil {
				t.Errorf("Lock in a transaction = %v, %v", lock, err)
			}
			if err := cache.Hit(tx, "login", "ann", limit); err != nil {
				t.Errorf("Hit in a transaction = %v", err)
			}
			if err := cache.Put(tx, "value", 7, time.Hour); err != nil {
				t.Errorf("Put in a transaction = %v", err)
			}
			if n, err := cache.Increment(tx, "count", 1, time.Hour); n != 1 || err != nil {
				t.Errorf("Increment in a transaction = %d, %v", n, err)
			}
			return errRollback
		})
		if !errors.Is(err, errRollback) {
			t.Fatalf("Transaction = %v, want the rollback", err)
		}
		var n []int64
		if err := db.Select(ctx, &n, `SELECT count(*) FROM pg_tables WHERE tablename = 'rolled_back'`); err != nil || len(n) != 1 || n[0] != 0 {
			t.Errorf("the transaction did not roll back: %v, %v", n, err)
		}

		if lock, err := cache.Lock(ctx, "import", time.Hour); lock != nil || err != nil {
			t.Errorf("Lock after the rollback = %v, %v, want it still held", lock, err)
		}
		var limited cache.TooManyAttempts
		if err := cache.Hit(ctx, "login", "ann", limit); !errors.As(err, &limited) {
			t.Errorf("Hit after the rollback = %v, want TooManyAttempts: the first call still counts", err)
		}
		if v, ok, err := cache.Get[int](ctx, "value"); v != 7 || !ok || err != nil {
			t.Errorf("Get after the rollback = %d, %v, %v", v, ok, err)
		}
		if n, err := cache.Increment(ctx, "count", 1, time.Hour); n != 2 || err != nil {
			t.Errorf("Increment after the rollback = %d, %v, want 2", n, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestLockOwner(t *testing.T) {
	d := isolated(t)
	if err := d.Run(func(ctx context.Context) error {
		first, err := cache.Lock(ctx, "job", 100*time.Millisecond)
		if first == nil || err != nil {
			t.Fatalf("Lock = %v, %v", first, err)
		}
		time.Sleep(200 * time.Millisecond)
		second, err := cache.Lock(ctx, "job", time.Hour)
		if second == nil || err != nil {
			t.Fatalf("Lock after the first expired = %v, %v", second, err)
		}
		if err := first.Release(ctx); !errors.Is(err, cache.ErrLockLost) {
			t.Errorf("Release of the expired lock = %v, want ErrLockLost", err)
		}
		if lock, _ := cache.Lock(ctx, "job", time.Hour); lock != nil {
			t.Error("the expired owner released the second lock")
		}
		return second.Release(ctx)
	}); err != nil {
		t.Fatal(err)
	}
}

// The cache stays in the default database on a ctx of a named connection.
func TestNamedConnection(t *testing.T) {
	_, d := isolatedApp(t, origo.Options[core.App]{Env: origo.NewEnv(map[string]string{
		"DATABASE_CONNECTIONS": "reports", "DATABASE_REPORTS_URL": os.Getenv("ORIGO_TEST_POSTGRES_DSN"),
	})})
	if err := d.Run(func(ctx context.Context) error {
		if err := cache.Put(db.Connection(ctx, "reports"), "k", 7, time.Hour); err != nil {
			return err
		}
		if v, ok, err := cache.Get[int](ctx, "k"); v != 7 || !ok || err != nil {
			t.Errorf("Get = %d, %v, %v", v, ok, err)
		}
		return database.DropTable(ctx)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPrune(t *testing.T) {
	d := isolated(t)
	if err := d.Run(func(ctx context.Context) error {
		// The first write also deletes expired rows: were it "short", a slow machine could
		// let it expire before that, and leave nothing to Prune.
		if err := cache.Put(ctx, "long", 1, time.Hour); err != nil {
			return err
		}
		if err := cache.Put(ctx, "short", 1, 50*time.Millisecond); err != nil {
			return err
		}
		time.Sleep(100 * time.Millisecond)
		n, err := database.Prune(ctx, "cache")
		if n != 1 || err != nil {
			t.Errorf("Prune = %d, %v, want 1", n, err)
		}
		if _, ok, _ := cache.Get[int](ctx, "long"); !ok {
			t.Error("Prune deleted a live value")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestInvalidTable(t *testing.T) {
	_, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"CACHE_DRIVER": "database", "CACHE_URL": "x; DROP"}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[cache.Config](cfg).Drivers = []cache.Driver{database.Driver}
		},
	})
	if err == nil || !strings.Contains(err.Error(), "CACHE_URL") || strings.Contains(err.Error(), "DROP") {
		t.Errorf("New with an invalid table = %v, want an error that does not quote it", err)
	}
}

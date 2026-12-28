package sqlitetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/cache/cachetest"
	cachedb "github.com/go-origo/origo/cache/database"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/postgres"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/database/sqlite"
	sessiondb "github.com/go-origo/origo/session/database"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

// cacheInApp is a store whose calls use the ctx of an app invocation, where the
// database module lives, in place of the test's.
type cacheInApp struct {
	cache.Store
	ctx context.Context
}

//nolint:contextcheck // the database module lives in the app ctx
func (s cacheInApp) Get(_ context.Context, key string) ([]byte, bool, error) {
	return s.Store.Get(s.ctx, key)
}

//nolint:contextcheck // the database module lives in the app ctx
func (s cacheInApp) Put(_ context.Context, key string, value []byte, ttl time.Duration) error {
	return s.Store.Put(s.ctx, key, value, ttl)
}

//nolint:contextcheck // the database module lives in the app ctx
func (s cacheInApp) CompareAndSwap(_ context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	return s.Store.CompareAndSwap(s.ctx, key, old, value, ttl)
}

//nolint:contextcheck // the database module lives in the app ctx
func (s cacheInApp) Increment(_ context.Context, key string, by int64, ttl time.Duration) (int64, error) {
	return s.Store.Increment(s.ctx, key, by, ttl)
}

//nolint:contextcheck // the database module lives in the app ctx
func (s cacheInApp) Forget(_ context.Context, key string) error { return s.Store.Forget(s.ctx, key) }

//nolint:contextcheck // the database module lives in the app ctx
func (s cacheInApp) ForgetIf(_ context.Context, key string, value []byte) (bool, error) {
	return s.Store.ForgetIf(s.ctx, key, value)
}

func cacheOptions(url string) origo.Options[core.App] {
	return origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"DATABASE_URL": url, "CACHE_DRIVER": "database", "CACHE_URL": "cache"}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[db.Config](cfg).Drivers = []db.Driver{sqlite.Driver, postgres.Driver}
			origo.Section[cache.Config](cfg).Drivers = []cache.Driver{cachedb.Driver}
		},
	}
}

// cacheApp returns a function that runs code inside an app that caches on url.
func cacheApp(t *testing.T, o origo.Options[core.App]) (*dbtest.DB, func(func(context.Context))) {
	t.Helper()
	opts, d := dbtest.Isolate(t, o)
	app, err := origo.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	run := func(f func(context.Context)) {
		t.Helper()
		if err := d.Run(func(ctx context.Context) error { f(ctx); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	return d, run
}

func TestDatabaseCacheStore(t *testing.T) {
	store, err := cachedb.Driver.Open("cache")
	if err != nil {
		t.Fatal(err)
	}
	for name, url := range map[string]string{"file": newFile(t), "memory": sqlite.Memory} {
		for create, table := range map[string]func(context.Context) error{
			"CreateTable": cachedb.CreateTable,
			"Table":       func(ctx context.Context) error { return schema.Create(ctx, "cache", cachedb.Table) },
		} {
			t.Run(name+"/"+create, func(t *testing.T) {
				_, run := cacheApp(t, cacheOptions(url))
				run(func(ctx context.Context) {
					must(t, table(ctx))
					cachetest.Run(t, func(*testing.T) cache.Store { return cacheInApp{store, ctx} })
					must(t, cachedb.DropTable(ctx))
				})
			})
		}
	}
}

// The listener also sees what the cache and the sessions do in the database, as
// db.Config.QueryListener says.
func TestQueryListenerSeesTheStores(t *testing.T) {
	o := cacheOptions(sqlite.Memory)
	configure := o.Configure
	var seen []string
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		configure(cfg, env)
		origo.Section[db.Config](cfg).QueryListener = func(_ context.Context, q db.ExecutedQuery) { seen = append(seen, q.SQL) }
	}
	sessions, err := sessiondb.Driver.Open("sessions", "")
	must(t, err)
	_, run := cacheApp(t, o)
	run(func(ctx context.Context) {
		must(t, cachedb.CreateTable(ctx))
		must(t, sessiondb.CreateTable(ctx))
		seen = nil
		must(t, cache.Put(ctx, "k", 1, time.Hour))
		_, _, err := sessions.Read(ctx, strings.Repeat("0", 64))
		must(t, err)
	})
	if got := strings.Join(seen, "\n"); len(seen) != 2 || !strings.Contains(got, "cache") || !strings.Contains(got, "sessions") {
		t.Errorf("the listener saw %q", seen)
	}
}

// The code of an app is the same on SQLite and PostgreSQL.
func TestDatabaseCacheInAnApp(t *testing.T) {
	type stats struct{ Users int }
	type app struct {
		core.Core[app]
		Migrations migrate.Commands[app]
	}
	migrations := []migrate.Migration{{Name: "2026_12_28_090000_create_cache_table", Run: cachedb.CreateTable}}
	for name, target := range sessionTargets(t) {
		t.Run(name, func(t *testing.T) {
			loads := 0
			loadStats := func(context.Context) (stats, error) { loads++; return stats{Users: 7}, nil }
			o := cacheOptions(target.url)
			opts, _ := dbtest.Isolate(t, origo.Options[app]{
				App:       app{Migrations: migrate.New[app](migrate.Options{Migrations: migrations})},
				Config:    origo.Config{HTTP: &web.Config{}, CLI: &cli.Config{}},
				Env:       o.Env,
				Configure: o.Configure,
				Routes: func(a *app) {
					a.HTTP("GET /stats").Command(func(ctx context.Context, _ core.NoInput) (stats, core.NoErrors) {
						out, err := cache.Remember(ctx, "stats", time.Minute, loadStats)
						if err != nil {
							t.Error(err)
						}
						return out, nil
					})
				},
			})
			c := origotest.New(t, opts)
			c.CLI("migrate", "--yes").OK()
			for range 2 {
				c.HTTP("GET /stats").OK().JSON("Users", 7)
			}
			if loads != 1 {
				t.Errorf("%d loads, want 1", loads)
			}
		})
	}
}

// Values and locks survive a restart.
func TestDatabaseCacheAfterARestart(t *testing.T) {
	url := newFile(t)
	inNewApp(t, url, func(ctx context.Context) {
		must(t, cachedb.CreateTable(ctx), cache.Put(ctx, "k", 7, time.Hour))
		if lock, err := cache.Lock(ctx, "job", time.Hour); lock == nil || err != nil {
			t.Errorf("Lock = %v, %v", lock, err)
		}
	})
	inNewApp(t, url, func(ctx context.Context) {
		if v, ok, err := cache.Get[int](ctx, "k"); v != 7 || !ok || err != nil {
			t.Errorf("Get = %d, %v, %v", v, ok, err)
		}
		if lock, err := cache.Lock(ctx, "job", time.Hour); lock != nil || err != nil {
			t.Errorf("Lock = %v, %v, want it still held", lock, err)
		}
	})
}

// inNewApp runs f in an app of its own on url and closes the app.
func inNewApp(t *testing.T, url string, f func(context.Context)) {
	t.Helper()
	var cmd *core.Command[core.NoInput, core.NoOutput]
	o := cacheOptions(url)
	o.Routes = func(a *core.App) {
		cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			f(ctx)
			return core.NoOutput{}, nil
		})
	}
	app, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Call(context.Background(), core.NoInput{}); err != nil {
		t.Error(err)
	}
	must(t, app.Close(context.Background()))
}

// On SQLite the cache joins the transaction: a second connection would wait for it
// until busy_timeout (5s) and fail.
func TestDatabaseCacheJoinsTheTransaction(t *testing.T) {
	limit := cache.Limit{Max: 1, Per: time.Hour}
	for name, url := range map[string]string{"file": newFile(t), "memory": sqlite.Memory} {
		t.Run(name, func(t *testing.T) {
			_, run := cacheApp(t, cacheOptions(url))
			run(func(ctx context.Context) {
				must(t, cachedb.CreateTable(ctx), exec(ctx, `CREATE TABLE posts (id integer)`))
				var lock *cache.Held
				use := func(tx context.Context) {
					t.Helper()
					var err error
					if lock, err = cache.Lock(tx, "import", time.Hour); lock == nil || err != nil {
						t.Fatalf("Lock = %v, %v", lock, err)
					}
					must(t, exec(tx, `INSERT INTO posts VALUES (1)`),
						cache.Hit(tx, "login", "ann", limit), cache.Put(tx, "value", 7, time.Hour))
					if n, err := cache.Increment(tx, "count", 1, time.Hour); n != 1 || err != nil {
						t.Errorf("Increment = %d, %v", n, err)
					}
					if v, ok, err := cache.Get[int](tx, "value"); v != 7 || !ok || err != nil {
						t.Errorf("Get = %d, %v, %v", v, ok, err)
					}
				}
				start := time.Now()
				errRollback := errors.New("roll back")
				if err := db.Transaction(ctx, func(tx context.Context) error { use(tx); return errRollback }); !errors.Is(err, errRollback) {
					t.Fatalf("Transaction = %v", err)
				}
				// The rollback undid all of it, so the same calls succeed again.
				if err := lock.Release(ctx); !errors.Is(err, cache.ErrLockLost) {
					t.Errorf("Release after the rollback = %v, want ErrLockLost", err)
				}
				if n := rowCount(t, ctx, "cache"); n != 0 {
					t.Errorf("%d rows after the rollback", n)
				}
				must(t, db.Transaction(ctx, func(tx context.Context) error { use(tx); return nil }))
				if held, err := cache.Lock(ctx, "import", time.Hour); held != nil || err != nil {
					t.Errorf("Lock after the commit = %v, %v, want it held", held, err)
				}
				var limited cache.TooManyAttempts
				if err := cache.Hit(ctx, "login", "ann", limit); !errors.As(err, &limited) {
					t.Errorf("Hit after the commit = %v, want TooManyAttempts", err)
				}
				must(t, lock.Release(ctx))
				if d := time.Since(start); d > 4*time.Second {
					t.Errorf("the calls took %s: one waited for the transaction", d)
				}
			})
		})
	}
}

// A Remember in a transaction must not wait for a call that loads the same key, whose
// Put waits for that transaction.
func TestDatabaseCacheRememberInATransaction(t *testing.T) {
	_, run := cacheApp(t, cacheOptions(newFile(t)))
	run(func(ctx context.Context) {
		must(t, cachedb.CreateTable(ctx), exec(ctx, `CREATE TABLE posts (id integer)`))
		loading, written := make(chan struct{}), make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			_, err := cache.Remember(ctx, "k", time.Hour, func(context.Context) (int, error) {
				close(loading)
				<-written
				return 1, nil
			})
			if err != nil {
				t.Error(err)
			}
		})
		<-loading
		start := time.Now()
		if err := db.Transaction(ctx, func(tx context.Context) error {
			err := exec(tx, `INSERT INTO posts VALUES (1)`)
			close(written)
			if err != nil {
				return err
			}
			v, err := cache.Remember(tx, "k", time.Hour, func(context.Context) (int, error) { return 2, nil })
			if v != 2 {
				t.Errorf("Remember = %d", v)
			}
			return err
		}); err != nil {
			t.Error(err)
		}
		wg.Wait()
		if d := time.Since(start); d > 4*time.Second {
			t.Errorf("took %s: the two calls waited for each other", d)
		}
	})
}

func TestDatabaseCacheLockHasOneWinner(t *testing.T) {
	for name, url := range map[string]string{"file": newFile(t), "memory": sqlite.Memory} {
		t.Run(name, func(t *testing.T) {
			_, run := cacheApp(t, cacheOptions(url))
			run(func(ctx context.Context) {
				must(t, cachedb.CreateTable(ctx))
				var won atomic.Int64
				var wg sync.WaitGroup
				for range 50 {
					wg.Go(func() {
						if lock, err := cache.Lock(ctx, "job", time.Hour); err != nil {
							t.Error(err)
						} else if lock != nil {
							won.Add(1)
						}
					})
				}
				wg.Wait()
				if won.Load() != 1 {
					t.Errorf("%d winners, want 1", won.Load())
				}
			})
		})
	}
}

// Expiry follows the app's clock, in whole milliseconds rounded up.
func TestDatabaseCacheClock(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 500_300, time.UTC)) // 0.5003ms
	o := cacheOptions(newFile(t))
	o.Config.Clock = clock.Now
	_, run := cacheApp(t, o)
	run(func(ctx context.Context) {
		must(t, cachedb.CreateTable(ctx))
		live := func(key string, want bool) {
			t.Helper()
			if _, ok, err := cache.Get[int](ctx, key); ok != want || err != nil {
				t.Errorf("Get(%s) = %v, %v, want %v", key, ok, err, want)
			}
		}
		must(t, cache.Put(ctx, "tiny", 1, 1), cache.Put(ctx, "second", 1, time.Second), cache.Put(ctx, "forever", 1, cache.Forever))
		var column string
		must(t, db.SelectOne(ctx, &column, `SELECT group_concat(DISTINCT typeof(expires_at) || ' ' || typeof(value)) FROM cache`))
		if column != "integer blob" {
			t.Errorf("columns = %s", column)
		}
		live("tiny", true)
		clock.Travel(time.Millisecond)
		live("tiny", false)
		clock.Travel(time.Second - time.Millisecond - 1)
		live("second", true)
		clock.Travel(time.Millisecond)
		live("second", false)
		if n, err := cachedb.Prune(ctx, "cache"); n != 2 || err != nil {
			t.Errorf("Prune = %d, %v, want 2", n, err)
		}
		clock.Travel(100 * 365 * 24 * time.Hour)
		live("forever", true)
	})
}

func TestDatabaseCachePrunesInBatches(t *testing.T) {
	d, run := cacheApp(t, cacheOptions(newFile(t)))
	run(func(ctx context.Context) {
		must(t, cachedb.CreateTable(ctx), cache.Put(ctx, "live", 1, time.Hour), exec(ctx,
			`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 2500)
			INSERT INTO cache (key, value, expires_at) SELECT 'old' || i, x'31', i FROM n`))
		d.Reset()
		if n, err := cachedb.Prune(ctx, "cache"); n != 2500 || err != nil {
			t.Errorf("Prune = %d, %v, want 2500", n, err)
		}
		if n := d.Stats().Writes; n != 3 {
			t.Errorf("%d statements, want 3 batches", n)
		}
		if n := rowCount(t, ctx, "cache"); n != 1 {
			t.Errorf("%d rows left, want the live one", n)
		}
	})
}

// Writes delete expired rows once an hour, a batch at a time, also in a transaction.
func TestDatabaseCachePrunesOnWrites(t *testing.T) {
	limit := cache.Limit{Max: 1, Per: time.Minute}
	for name, target := range sessionTargets(t) {
		t.Run(name, func(t *testing.T) {
			clock := origotest.FreezeTime(time.Now())
			o := cacheOptions(target.url)
			o.Config.Clock = clock.Now
			_, run := cacheApp(t, o)
			run(func(ctx context.Context) {
				left := func(want int64) {
					t.Helper()
					if n := rowCount(t, ctx, "cache"); n != want {
						t.Errorf("%d rows, want %d", n, want)
					}
				}
				insert := `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1500)
					INSERT INTO cache (key, value, expires_at) SELECT 'old' || i, `
				if target.driver.Dialect == db.SQLite {
					insert += `x'31', i FROM n`
				} else {
					insert += `'1', now() - interval '1 second' FROM n`
				}
				must(t, cachedb.CreateTable(ctx), cache.Put(ctx, "live", 1, 3*time.Hour), exec(ctx, insert))
				clock.Travel(59 * time.Minute)
				must(t, cache.Put(ctx, "live", 1, 3*time.Hour))
				left(1501)
				clock.Travel(time.Minute)
				must(t, cache.Hit(ctx, "login", "ann", limit))
				left(502)
				must(t, db.Transaction(ctx, func(tx context.Context) error { return cache.Hit(tx, "login", "bob", limit) }))
				left(3)
				if v, ok, err := cache.Get[int](ctx, "live"); v != 1 || !ok || err != nil {
					t.Errorf("Get = %d, %v, %v", v, ok, err)
				}
			})
		})
	}
}

func TestDatabaseCacheWithoutItsTable(t *testing.T) {
	for name, target := range sessionTargets(t) {
		t.Run(name, func(t *testing.T) {
			_, run := cacheApp(t, cacheOptions(target.url))
			run(func(ctx context.Context) {
				_, _, get := cache.Get[int](ctx, "k")
				_, prune := cachedb.Prune(ctx, "nope")
				for _, err := range []error{get, prune, cache.Put(ctx, "k", 1, time.Hour)} {
					if _, ok := errors.AsType[*db.Error](err); !ok || !strings.Contains(err.Error(), "CreateTable") {
						t.Errorf("error = %v, want a db.Error with a hint", err)
					}
				}
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				if err := cache.Put(canceled, "k", 1, time.Hour); !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "CreateTable") {
					t.Errorf("canceled = %v", err)
				}
			})
		})
	}
}

// In a transaction the calls follow its rule, as the package doc says.
func TestDatabaseCacheIsOneOperationOfTheTransaction(t *testing.T) {
	_, run := cacheApp(t, cacheOptions(newFile(t)))
	run(func(ctx context.Context) {
		must(t, cachedb.CreateTable(ctx), exec(ctx, `CREATE TABLE posts (id integer)`), exec(ctx, `INSERT INTO posts VALUES (1)`))
		must(t, db.Transaction(ctx, func(tx context.Context) error {
			for _, err := range db.CursorRows[struct{ ID int64 }](tx, db.Table("posts")) {
				if err != nil {
					return err
				}
				if _, err := cache.Increment(tx, "n", 1, time.Hour); !errors.Is(err, db.ErrInvalidQuery) {
					t.Errorf("Increment while a cursor is read = %v, want ErrInvalidQuery", err)
				}
			}
			_, err := cache.Increment(tx, "n", 1, time.Hour)
			return err
		}))
	})
}

// The cache stays in the default database on a ctx of a named connection.
func TestDatabaseCacheIgnoresTheNamedConnection(t *testing.T) {
	o := cacheOptions(newFile(t))
	o.Env = o.Env.With(map[string]string{"DATABASE_CONNECTIONS": "reports", "DATABASE_REPORTS_URL": newFile(t)})
	_, run := cacheApp(t, o)
	run(func(ctx context.Context) {
		must(t, cachedb.CreateTable(ctx))
		reports := db.Connection(ctx, "reports")
		must(t, cache.Put(reports, "k", 7, time.Hour), db.Transaction(reports, func(tx context.Context) error {
			return cache.Put(tx, "in", 1, time.Hour)
		}))
		if n := rowCount(t, ctx, "cache"); n != 2 {
			t.Errorf("%d rows, want 2", n)
		}
		if n, err := cachedb.Prune(reports, "cache"); n != 0 || err != nil {
			t.Errorf("Prune = %d, %v", n, err)
		}
	})
}

// peerURL makes TestDatabaseCacheBetweenProcesses the second process.
const peerURL = "ORIGO_TEST_CACHE_PEER_URL"

func TestDatabaseCacheBetweenProcesses(t *testing.T) {
	const locks = 50
	compete := func(ctx context.Context) (won int64) {
		var n atomic.Int64
		var wg sync.WaitGroup
		for i := range locks {
			wg.Go(func() {
				lock, err := cache.Lock(ctx, fmt.Sprint("job:", i), time.Hour)
				if err != nil {
					t.Error(err)
				} else if lock != nil {
					n.Add(1)
				}
				if _, err := cache.Increment(ctx, "calls", 1, time.Hour); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		return n.Load()
	}
	if url := os.Getenv(peerURL); url != "" {
		inNewApp(t, url, func(ctx context.Context) { must(t, cache.Put(ctx, "peer", compete(ctx), time.Hour)) })
		return
	}
	url := newFile(t)
	inNewApp(t, url, func(ctx context.Context) {
		must(t, cachedb.CreateTable(ctx))
		var out bytes.Buffer
		peer := osexec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
		peer.Env = append(os.Environ(), peerURL+"="+url)
		peer.Stdout, peer.Stderr = &out, &out
		must(t, peer.Start())
		won := compete(ctx)
		if err := peer.Wait(); err != nil {
			t.Fatalf("the other process: %v\n%s", err, out.Bytes())
		}
		other, _, err := cache.Get[int64](ctx, "peer")
		must(t, err)
		if won+other != locks {
			t.Errorf("the processes took %d and %d of %d locks", won, other, locks)
		}
		if n, _, err := cache.Get[int64](ctx, "calls"); n != 2*locks || err != nil {
			t.Errorf("calls = %d, %v, want %d", n, err, 2*locks)
		}
	})
}

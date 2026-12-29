package migrate_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql/driver"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/schema"
)

// dsnVar is the only variable the integration tests read; they never fall
// back to DATABASE_URL.
const dsnVar = "ORIGO_TEST_POSTGRES_DSN"

// pgDriver is a test-only copy of database/postgres, which this module
// cannot require until it is published.
var pgDriver = db.Driver{
	Name: "postgres", Schemes: []string{"postgres"}, Dialect: db.Postgres,
	Connect: func(u string) (driver.Connector, error) {
		cfg, err := pgx.ParseConfig(u)
		if err != nil {
			return nil, errors.New("invalid URL")
		}
		return stdlib.GetConnector(*cfg), nil
	},
}

type Post struct {
	ID    int64
	Title string
}

type testApp struct {
	app *core.App
	cmd *core.Command[core.NoInput, core.NoOutput]
	fn  func(context.Context) error
	out bytes.Buffer
}

func (a *testApp) run(t *testing.T, fn func(context.Context) error) error {
	t.Helper()
	var err error
	a.fn = func(ctx context.Context) error { err = fn(ctx); return nil }
	if _, cerr := a.cmd.Call(context.Background(), core.NoInput{}); cerr != nil {
		t.Fatal(cerr)
	}
	return err
}

func dsn(t *testing.T) string {
	t.Helper()
	d := os.Getenv(dsnVar)
	if d == "" {
		if os.Getenv("CI") != "" {
			t.Fatalf("%s is required in CI", dsnVar)
		}
		t.Skipf("set %s to a disposable PostgreSQL database", dsnVar)
	}
	return d
}

// newApp returns an app on schema, with the migrate commands for opts.
func newApp(t *testing.T, schemaName string, opts migrate.Options) *testApp {
	t.Helper()
	u, err := url.Parse(dsn(t))
	if err != nil {
		t.Fatal("bad DSN")
	}
	q := u.Query()
	q.Set("search_path", schemaName)
	u.RawQuery = q.Encode()
	a := &testApp{}
	app, err := origo.New(origo.Options[core.App]{
		Config: origo.Config{Channels: []core.Channel{cli.New(cli.Config{Out: &a.out, Err: &a.out, In: strings.NewReader("")})}},
		Env:    origo.NewEnv(map[string]string{"DATABASE_URL": u.String()}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[db.Config](cfg)
			c.Drivers = []db.Driver{pgDriver}
			c.MaxConnections, c.MaxIdleConnections = 4, 4
			c.Models = []db.Model{model.Of[Post]()}
		},
		Register: func(app *core.App) {
			if err := migrate.Register(app, opts); err != nil {
				t.Fatal(err)
			}
			a.cmd = app.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, a.fn(ctx)
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	a.app = app
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	return a
}

// newSchema creates a disposable schema and drops it at the end.
func newSchema(t *testing.T) string {
	t.Helper()
	name := "origo_mig_" + strings.ToLower(rand.Text()[:12])
	a := newApp(t, name, migrate.Options{})
	if err := a.run(t, func(ctx context.Context) error {
		_, err := db.Exec(ctx, "CREATE SCHEMA "+name)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = a.run(t, func(ctx context.Context) error {
			_, err := db.Exec(ctx, "DROP SCHEMA IF EXISTS "+name+" CASCADE")
			return err
		})
	})
	return name
}

var createPosts = migrate.Migration{Name: "2026_01_01_000000_create_posts", Run: func(ctx context.Context) error {
	return schema.Create(ctx, "posts", func(t *schema.Blueprint) {
		t.ID()
		t.String("title").Unique()
	})
}}

var seedPost = migrate.Migration{Name: "2026_01_02_000000_seed_post", Run: func(ctx context.Context) error {
	return model.Create(ctx, &Post{Title: "first"})
}}

func count(t *testing.T, a *testApp, query string) int64 {
	t.Helper()
	var n int64
	if err := a.run(t, func(ctx context.Context) error { return db.SelectOne(ctx, &n, query) }); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestUpStatusAndRerun(t *testing.T) {
	s := newSchema(t)
	opts := migrate.Options{Migrations: []migrate.Migration{seedPost, createPosts}}
	a := newApp(t, s, opts)
	var applied []migrate.Applied
	if err := a.run(t, func(ctx context.Context) (err error) {
		applied, err = migrate.Up(ctx, opts)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(applied) != 2 || applied[0].Name != createPosts.Name || applied[0].Version != 20260101000000 {
		t.Fatalf("applied = %+v", applied)
	}
	if n := count(t, a, "SELECT count(*) FROM posts"); n != 1 {
		t.Fatalf("posts = %d", n)
	}
	if err := a.run(t, func(ctx context.Context) (err error) {
		applied, err = migrate.Up(ctx, opts)
		return err
	}); err != nil || len(applied) != 0 {
		t.Fatalf("second run: %v %+v", err, applied)
	}
	var states []migrate.State
	if err := a.run(t, func(ctx context.Context) (err error) {
		states, err = migrate.Status(ctx, migrate.Options{Migrations: []migrate.Migration{createPosts}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(states) != 2 || states[0].Status != "applied" || states[0].AppliedAt == nil ||
		states[1].Status != "missing" || states[1].Version != 20260102000000 {
		t.Fatalf("states = %+v", states)
	}
}

func TestStatusIsReadOnly(t *testing.T) {
	s := newSchema(t)
	a := newApp(t, s, migrate.Options{})
	var states []migrate.State
	if err := a.run(t, func(ctx context.Context) (err error) {
		states, err = migrate.Status(ctx, migrate.Options{Migrations: []migrate.Migration{createPosts}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 || states[0].Status != "pending" {
		t.Fatalf("states = %+v", states)
	}
	if n := count(t, a, "SELECT count(*) FROM pg_tables WHERE schemaname = current_schema()"); n != 0 {
		t.Fatalf("status created %d tables", n)
	}
}

func TestFailedMigrationLeavesNothing(t *testing.T) {
	s := newSchema(t)
	broken := migrate.Migration{Name: "2026_01_03_000000_broken", Run: func(ctx context.Context) error {
		if err := schema.Create(ctx, "tags", func(t *schema.Blueprint) { t.ID() }); err != nil {
			return err
		}
		if err := model.Create(ctx, &Post{Title: "second"}); err != nil {
			return err
		}
		return errors.New("boom")
	}}
	opts := migrate.Options{Migrations: []migrate.Migration{createPosts, seedPost, broken}}
	a := newApp(t, s, opts)
	var applied []migrate.Applied
	err := a.run(t, func(ctx context.Context) (err error) {
		applied, err = migrate.Up(ctx, opts)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "2026_01_03_000000_broken") || len(applied) != 2 {
		t.Fatalf("err = %v, applied = %+v", err, applied)
	}
	if n := count(t, a, "SELECT count(*) FROM posts"); n != 1 {
		t.Fatalf("posts = %d", n)
	}
	if n := count(t, a, "SELECT count(*) FROM pg_tables WHERE schemaname = current_schema() AND tablename = 'tags'"); n != 0 {
		t.Fatal("the failed DDL stayed")
	}
	if n := count(t, a, "SELECT count(*) FROM goose_db_version WHERE version_id = 20260103000000"); n != 0 {
		t.Fatal("the failed version was recorded")
	}
}

func TestMigrationContextRejectsAfterCommit(t *testing.T) {
	s := newSchema(t)
	var got error
	m := migrate.Migration{Name: "2026_01_04_000000_after", Run: func(ctx context.Context) error {
		got = db.AfterCommit(ctx, func(context.Context) error { return nil })
		return nil
	}}
	opts := migrate.Options{Migrations: []migrate.Migration{m}}
	a := newApp(t, s, opts)
	if err := a.run(t, func(ctx context.Context) error { _, err := migrate.Up(ctx, opts); return err }); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(got, db.ErrUnsupported) {
		t.Fatalf("AfterCommit = %v", got)
	}
}

func TestNoTransactionConcurrentIndex(t *testing.T) {
	s := newSchema(t)
	var inTx error
	idx := migrate.Migration{Name: "2026_01_05_000000_index", NoTransaction: true, Run: func(ctx context.Context) error {
		return schema.CreateIndexConcurrently(ctx, "posts", false, "title", "id")
	}}
	bad := migrate.Migration{Name: "2026_01_06_000000_index_tx", Run: func(ctx context.Context) error {
		inTx = schema.CreateIndexConcurrently(ctx, "posts", false, "id", "title")
		return nil
	}}
	opts := migrate.Options{Migrations: []migrate.Migration{createPosts, idx, bad}}
	a := newApp(t, s, opts)
	if err := a.run(t, func(ctx context.Context) error { _, err := migrate.Up(ctx, opts); return err }); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(inTx, db.ErrUnsupported) {
		t.Fatalf("in a transaction: %v", inTx)
	}
	if n := count(t, a, "SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'posts_title_id_index'"); n != 1 {
		t.Fatal("index missing")
	}
}

func TestOutOfOrderFailsClosed(t *testing.T) {
	s := newSchema(t)
	a := newApp(t, s, migrate.Options{})
	later := migrate.Options{Migrations: []migrate.Migration{seedPost, createPosts}}
	if err := a.run(t, func(ctx context.Context) error {
		_, err := migrate.Up(ctx, migrate.Options{Migrations: []migrate.Migration{createPosts}})
		if err != nil {
			return err
		}
		_, err = migrate.Up(ctx, migrate.Options{Migrations: []migrate.Migration{createPosts,
			{Name: "2026_02_01_000000_later", Run: func(context.Context) error { return nil }}}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	err := a.run(t, func(ctx context.Context) error { _, err := migrate.Up(ctx, later); return err })
	if err == nil {
		t.Fatal("an older pending migration ran after a newer one")
	}
}

func TestConcurrentRunnersApplyOnce(t *testing.T) {
	s := newSchema(t)
	var mu sync.Mutex
	runs := 0
	slow := migrate.Migration{Name: "2026_01_02_000000_count", Run: func(ctx context.Context) error {
		mu.Lock()
		runs++
		mu.Unlock()
		_, err := db.Exec(ctx, "SELECT pg_sleep(0.2)")
		return err
	}}
	opts := migrate.Options{Migrations: []migrate.Migration{createPosts, slow}}
	apps := []*testApp{newApp(t, s, opts), newApp(t, s, opts)}
	var wg sync.WaitGroup
	errs := make([]error, len(apps))
	for i, a := range apps {
		wg.Go(func() {
			errs[i] = a.run(t, func(ctx context.Context) error { _, err := migrate.Up(ctx, opts); return err })
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if runs != 1 {
		t.Fatalf("ran %d times", runs)
	}
}

func TestSeedRollbackAndSelection(t *testing.T) {
	s := newSchema(t)
	ok := migrate.Seeder{Name: "posts", Run: func(ctx context.Context) error { return model.Create(ctx, &Post{Title: "seeded"}) }}
	fail := migrate.Seeder{Name: "fail", Run: func(context.Context) error { return errors.New("boom") }}
	opts := migrate.Options{Migrations: []migrate.Migration{createPosts}, Seeders: []migrate.Seeder{ok, fail}}
	a := newApp(t, s, opts)
	if err := a.run(t, func(ctx context.Context) error { _, err := migrate.Up(ctx, opts); return err }); err != nil {
		t.Fatal(err)
	}
	if err := a.run(t, func(ctx context.Context) error { _, err := migrate.Seed(ctx, opts); return err }); err == nil {
		t.Fatal("seed did not fail")
	}
	if n := count(t, a, "SELECT count(*) FROM posts"); n != 0 {
		t.Fatalf("a failed seed run kept %d rows", n)
	}
	if err := a.run(t, func(ctx context.Context) error { _, err := migrate.Seed(ctx, opts, "nope"); return err }); err == nil {
		t.Fatal("unknown seeder accepted")
	}
	var done []string
	if err := a.run(t, func(ctx context.Context) (err error) { done, err = migrate.Seed(ctx, opts, "posts"); return err }); err != nil || len(done) != 1 {
		t.Fatalf("named seed: %v %v", err, done)
	}
}

func TestFreshRefusalsAndRun(t *testing.T) {
	s := newSchema(t)
	base := migrate.Options{Migrations: []migrate.Migration{createPosts, seedPost}, FreshSchema: s, Disposable: []string{"testing"}}
	for _, env := range []string{"", "production", "staging"} {
		o := base
		o.Environment = env
		a := newApp(t, s, o)
		err := a.run(t, func(ctx context.Context) error { _, err := migrate.Fresh(ctx, o); return err })
		if !errors.Is(err, migrate.ErrRefused) {
			t.Fatalf("%q: %v", env, err)
		}
		// The CLI command refuses even with --yes.
		if err := a.app.Exec(context.Background(), "migrate:fresh", "--yes"); err == nil {
			t.Fatalf("%q: CLI fresh ran", env)
		}
	}
	o := base
	o.Environment, o.FreshSchema = "testing", ""
	a := newApp(t, s, o)
	if err := a.run(t, func(ctx context.Context) error { _, err := migrate.Fresh(ctx, o); return err }); !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "FreshSchema") {
		t.Fatalf("no FreshSchema: %v", err)
	}
	o.FreshSchema = s
	a = newApp(t, s, o)
	for range 2 {
		if err := a.app.Exec(context.Background(), "migrate:fresh", "--yes"); err != nil {
			t.Fatal(err, a.out.String())
		}
		if n := count(t, a, "SELECT count(*) FROM posts"); n != 1 {
			t.Fatalf("posts = %d", n)
		}
	}
}

// TestFreshRefusesASchemaOutsideTheSearchPath: dropping a schema that does
// not hold the version table would leave the versions marked applied and Up
// would report success over an empty schema.
func TestFreshRefusesASchemaOutsideTheSearchPath(t *testing.T) {
	fresh, other := newSchema(t), newSchema(t)
	o := migrate.Options{Migrations: []migrate.Migration{createPosts, seedPost}, FreshSchema: fresh, Disposable: []string{"testing"}, Environment: "testing"}

	// The versions live in other, first in its search path.
	elsewhere := newApp(t, other, o)
	if err := elsewhere.run(t, func(ctx context.Context) error { _, err := migrate.Up(ctx, o); return err }); err != nil {
		t.Fatal(err)
	}
	// FreshSchema is not the current schema.
	if err := elsewhere.run(t, func(ctx context.Context) error { _, err := migrate.Fresh(ctx, o); return err }); !errors.Is(err, migrate.ErrRefused) {
		t.Fatalf("fresh with another current schema: %v", err)
	}
	// FreshSchema comes first, but the version table the path finds is in other.
	both := newApp(t, fresh+","+other, o)
	if err := both.run(t, func(ctx context.Context) error { _, err := migrate.Fresh(ctx, o); return err }); !errors.Is(err, migrate.ErrRefused) {
		t.Fatalf("fresh with the versions in another schema: %v", err)
	}
	if n := count(t, elsewhere, "SELECT count(*) FROM posts"); n != 1 {
		t.Fatalf("posts in %s = %d after the refusals", other, n)
	}
}

func TestCommandsAreCLIOnly(t *testing.T) {
	s := newSchema(t)
	a := newApp(t, s, migrate.Options{Migrations: []migrate.Migration{createPosts}, Environment: "local"})
	names := map[string]bool{}
	for _, info := range a.app.Commands() {
		name := info.Address("cli")
		if !strings.HasPrefix(name, "migrate") && !strings.HasPrefix(name, "db:") {
			continue
		}
		names[name] = true
		for _, ch := range []string{"http", "mcp", "ws", "grpc", "cron"} {
			if info.Address(ch) != "" {
				t.Errorf("%s is on %s", name, ch)
			}
		}
	}
	if len(names) != 4 {
		t.Fatalf("commands = %v", names)
	}
	if err := a.app.Exec(context.Background(), "migrate"); err != nil {
		t.Fatal(err, a.out.String())
	}
	if !strings.Contains(a.out.String(), createPosts.Name) || strings.Contains(a.out.String(), "password") {
		t.Fatalf("output: %s", a.out.String())
	}
	a.out.Reset()
	if err := a.app.Exec(context.Background(), "migrate:status"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.out.String(), `"applied"`) || strings.Contains(a.out.String(), "search_path") {
		t.Fatalf("status: %s", a.out.String())
	}
}

func TestProductionAsksToConfirm(t *testing.T) {
	s := newSchema(t)
	a := newApp(t, s, migrate.Options{Migrations: []migrate.Migration{createPosts}, Environment: "production"})
	if err := a.app.Exec(context.Background(), "migrate"); err == nil {
		t.Fatal("migrate ran without confirmation")
	}
	if n := count(t, a, "SELECT count(*) FROM pg_tables WHERE schemaname = current_schema()"); n != 0 {
		t.Fatal("declined migrate wrote")
	}
	if err := a.app.Exec(context.Background(), "migrate", "--yes"); err != nil {
		t.Fatal(err)
	}
}

func TestInvalidOptions(t *testing.T) {
	noop := func(context.Context) error { return nil }
	cases := map[string]migrate.Options{
		"format":     {Migrations: []migrate.Migration{{Name: "create_posts", Run: noop}}},
		"calendar":   {Migrations: []migrate.Migration{{Name: "2026_02_30_000000_x", Run: noop}}},
		"case":       {Migrations: []migrate.Migration{{Name: "2026_01_01_000000_Create", Run: noop}}},
		"nil run":    {Migrations: []migrate.Migration{{Name: "2026_01_01_000000_x"}}},
		"duplicate":  {Migrations: []migrate.Migration{{Name: "2026_01_01_000000_a", Run: noop}, {Name: "2026_01_01_000000_b", Run: noop}}},
		"seed name":  {Seeders: []migrate.Seeder{{Run: noop}}},
		"seed twice": {Seeders: []migrate.Seeder{{Name: "a", Run: noop}, {Name: "a", Run: noop}}},
		"schema":     {FreshSchema: "a.b"},
	}
	for name, o := range cases {
		if err := migrate.Register(nil, o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

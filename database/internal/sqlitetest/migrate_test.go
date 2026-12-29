package sqlitetest

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/database/sqlite"
)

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

// newFile returns the URL of a new database file.
func newFile(t *testing.T) string {
	return "sqlite://" + filepath.ToSlash(filepath.Join(t.TempDir(), "app.db"))
}

// newApp returns an app on url, with the migrate commands for opts.
func newApp(t *testing.T, url string, opts migrate.Options) *testApp {
	t.Helper()
	return newAppIn(t, "", url, opts)
}

// newAppIn is newApp with APP_ENV.
func newAppIn(t *testing.T, env, url string, opts migrate.Options) *testApp {
	t.Helper()
	a := &testApp{}
	app, err := origo.New(origo.Options[core.App]{
		Config: origo.Config{Channels: []core.Channel{cli.New(cli.Config{Out: &a.out, Err: &a.out, In: strings.NewReader("")})}},
		Env:    origo.NewEnv(map[string]string{"DATABASE_URL": url, "APP_ENV": env}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[db.Config](cfg)
			c.Drivers = []db.Driver{sqlite.Driver}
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
	for _, url := range []string{newFile(t), sqlite.Memory} {
		opts := migrate.Options{Migrations: []migrate.Migration{seedPost, createPosts}}
		a := newApp(t, url, opts)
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
			time.Since(*states[0].AppliedAt).Abs() > time.Hour || states[1].Status != "missing" || states[1].Version != 20260102000000 {
			t.Fatalf("states = %+v", states)
		}
	}
}

func TestStatusIsReadOnly(t *testing.T) {
	a := newApp(t, newFile(t), migrate.Options{})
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
	if n := count(t, a, "SELECT count(*) FROM sqlite_schema WHERE type = 'table'"); n != 0 {
		t.Fatalf("status created %d tables", n)
	}
}

func TestFailedMigrationLeavesNothing(t *testing.T) {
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
	a := newApp(t, newFile(t), opts)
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
	if n := count(t, a, "SELECT count(*) FROM sqlite_schema WHERE name = 'tags'"); n != 0 {
		t.Fatal("the failed DDL stayed")
	}
	if n := count(t, a, "SELECT count(*) FROM goose_db_version WHERE version_id = 20260103000000"); n != 0 {
		t.Fatal("the failed version was recorded")
	}
}

func TestMigrationContextRejectsAfterCommitAndConcurrentIndex(t *testing.T) {
	var after, concurrently, noTx error
	m := migrate.Migration{Name: "2026_01_04_000000_after", Run: func(ctx context.Context) error {
		after = db.AfterCommit(ctx, func(context.Context) error { return nil })
		concurrently = schema.CreateIndexConcurrently(ctx, "posts", false, "id", "title")
		return nil
	}}
	idx := migrate.Migration{Name: "2026_01_05_000000_index", NoTransaction: true, Run: func(ctx context.Context) error {
		noTx = schema.CreateIndexConcurrently(ctx, "posts", false, "title", "id")
		return schema.Table(ctx, "posts", func(t *schema.Blueprint) { t.Index("title", "id") })
	}}
	opts := migrate.Options{Migrations: []migrate.Migration{createPosts, m, idx}}
	a := newApp(t, newFile(t), opts)
	if err := a.run(t, func(ctx context.Context) error { _, err := migrate.Up(ctx, opts); return err }); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(after, db.ErrUnsupported) || !errors.Is(concurrently, db.ErrUnsupported) || !errors.Is(noTx, db.ErrUnsupported) {
		t.Fatalf("AfterCommit = %v, concurrently = %v, without a transaction = %v", after, concurrently, noTx)
	}
	if n := count(t, a, "SELECT count(*) FROM sqlite_schema WHERE type = 'index' AND name = 'posts_title_id_index'"); n != 1 {
		t.Fatal("index missing")
	}
}

func TestOutOfOrderFailsClosed(t *testing.T) {
	a := newApp(t, newFile(t), migrate.Options{})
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
	if err := a.run(t, func(ctx context.Context) error { _, err := migrate.Up(ctx, later); return err }); err == nil {
		t.Fatal("an older pending migration ran after a newer one")
	}
}

// TestConcurrentRunnersApplyOnce runs two apps on one file: the lock file
// makes the second wait for the first and find nothing pending.
func TestConcurrentRunnersApplyOnce(t *testing.T) {
	url := newFile(t)
	var mu sync.Mutex
	runs := 0
	slow := migrate.Migration{Name: "2026_01_02_000000_count", Run: func(ctx context.Context) error {
		mu.Lock()
		runs++
		mu.Unlock()
		time.Sleep(200 * time.Millisecond)
		return nil
	}}
	opts := migrate.Options{Migrations: []migrate.Migration{createPosts, slow}}
	apps := []*testApp{newApp(t, url, opts), newApp(t, url, opts)}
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
	path := strings.TrimPrefix(url, "sqlite://")
	if _, err := os.Stat(path + "-migrate.lock"); err != nil {
		t.Fatalf("lock file: %v", err)
	}
}

// TestLockTimeout holds the lock file in one runner and checks that another
// gives up after LockTimeout.
func TestLockTimeout(t *testing.T) {
	url := newFile(t)
	held, release := make(chan struct{}), make(chan struct{})
	hold := migrate.Migration{Name: "2026_01_02_000000_hold", Run: func(context.Context) error {
		close(held)
		<-release
		return nil
	}}
	first := newApp(t, url, migrate.Options{})
	second := newApp(t, url, migrate.Options{})
	done := make(chan error, 1)
	go func() {
		done <- first.run(t, func(ctx context.Context) error {
			_, err := migrate.Up(ctx, migrate.Options{Migrations: []migrate.Migration{createPosts, hold}})
			return err
		})
	}()
	<-held
	err := second.run(t, func(ctx context.Context) error {
		// Up checks for pending migrations before it locks.
		next := migrate.Migration{Name: "2026_01_03_000000_next", Run: func(context.Context) error { return nil }}
		_, err := migrate.Up(ctx, migrate.Options{Migrations: []migrate.Migration{createPosts, next}, LockTimeout: 200 * time.Millisecond})
		return err
	})
	close(release)
	if !errors.Is(err, migrate.ErrRefused) {
		t.Fatalf("the second runner did not wait for the lock: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestSeedRollbackAndSelection(t *testing.T) {
	ok := migrate.Seeder{Name: "posts", Run: func(ctx context.Context) error { return model.Create(ctx, &Post{Title: "seeded"}) }}
	fail := migrate.Seeder{Name: "fail", Run: func(context.Context) error { return errors.New("boom") }}
	opts := migrate.Options{Migrations: []migrate.Migration{createPosts}, Seeders: []migrate.Seeder{ok, fail}}
	a := newApp(t, sqlite.Memory, opts)
	if err := a.run(t, func(ctx context.Context) error { _, err := migrate.Up(ctx, opts); return err }); err != nil {
		t.Fatal(err)
	}
	if err := a.run(t, func(ctx context.Context) error { _, err := migrate.Seed(ctx, opts); return err }); err == nil {
		t.Fatal("seed did not fail")
	}
	if n := count(t, a, "SELECT count(*) FROM posts"); n != 0 {
		t.Fatalf("a failed seed run kept %d rows", n)
	}
	var done []string
	if err := a.run(t, func(ctx context.Context) (err error) { done, err = migrate.Seed(ctx, opts, "posts"); return err }); err != nil || len(done) != 1 {
		t.Fatalf("named seed: %v %v", err, done)
	}
}

// Without an environment, or in production, migrate asks and here nobody answers. The
// environment is APP_ENV unless Options names one, and --yes works in all of them.
func TestMigrateAsks(t *testing.T) {
	for _, c := range []struct {
		app, option string
		asks        string
	}{
		{"", "", "Write to the unnamed environment's database?"},
		{"production", "", "Write to the production database?"},
		{"local", "", ""},
		{"", "local", ""},
		{"local", "production", "Write to the production database?"},
	} {
		opts := migrate.Options{Migrations: []migrate.Migration{createPosts}, Environment: c.option}
		a := newAppIn(t, c.app, newFile(t), opts)
		for _, args := range [][]string{{"migrate"}, {"db:seed"}} {
			a.out.Reset()
			if err := a.app.Exec(context.Background(), args...); (err != nil) != (c.asks != "") || !strings.Contains(a.out.String(), c.asks) {
				t.Errorf("%+v: %s: %v\n%s", c, args, err, a.out.String())
			}
			if err := a.app.Exec(context.Background(), append(args, "--yes")...); err != nil {
				t.Errorf("%+v: %s --yes: %v", c, args, err)
			}
		}
	}
}

// migrate:fresh runs where APP_ENV is disposable, and asks there too.
func TestFreshTakesTheEnvironmentOfTheApp(t *testing.T) {
	for env, runs := range map[string]bool{"local": true, "staging": false, "production": false, "": false} {
		a := newAppIn(t, env, newFile(t), migrate.Options{Migrations: []migrate.Migration{createPosts}, Disposable: []string{"local", "production", ""}})
		if err := a.app.Exec(context.Background(), "migrate:fresh"); err == nil || !strings.Contains(a.out.String(), "Drop every table of the "+cmp.Or(env, "unnamed environment's")+" schema") {
			t.Errorf("%q: without an answer: %v\n%s", env, err, a.out.String())
		}
		if err := a.app.Exec(context.Background(), "migrate:fresh", "--yes"); (err == nil) != runs {
			t.Errorf("%q: %v", env, err)
		}
	}
}

// The command says what the database answered to the migration that failed, and the
// errors of the package still do not.
func TestFailedMigrationSaysWhy(t *testing.T) {
	broken := migrate.Migration{Name: "2026_01_03_000000_broken", Run: func(ctx context.Context) error {
		return schema.Table(ctx, "nowhere", func(t *schema.Blueprint) { t.String("note").Nullable() })
	}}
	var reported error
	opts := migrate.Options{Migrations: []migrate.Migration{createPosts, broken}, Environment: "testing", Disposable: []string{"testing"},
		OnFailure: func(_ context.Context, f migrate.Failure) { reported = f.Err }}
	a := newApp(t, newFile(t), opts)
	for _, args := range [][]string{{"migrate"}, {"migrate:fresh", "--yes"}} {
		err := a.app.Exec(context.Background(), args...)
		if err == nil || !strings.Contains(err.Error(), "migration 2026_01_03_000000_broken failed: ") || !strings.Contains(err.Error(), "no such table: nowhere") {
			t.Errorf("%s: %v", args, err)
		}
		if reported == nil || strings.Contains(reported.Error(), "no such table") {
			t.Errorf("%s: OnFailure got %v", args, reported)
		}
	}
}

func TestFreshRefusalsAndRun(t *testing.T) {
	for url, schema := range map[string]string{newFile(t): "", sqlite.Memory: "main"} {
		base := migrate.Options{Migrations: []migrate.Migration{createPosts, seedPost}, FreshSchema: schema, Disposable: []string{"testing"}}
		for _, env := range []string{"", "production", "staging"} {
			o := base
			o.Environment = env
			a := newApp(t, url, o)
			if err := a.run(t, func(ctx context.Context) error { _, err := migrate.Fresh(ctx, o); return err }); !errors.Is(err, migrate.ErrRefused) {
				t.Fatalf("%q: %v", env, err)
			}
		}
		o := base
		o.Environment, o.FreshSchema = "testing", "public"
		a := newApp(t, url, o)
		if err := a.run(t, func(ctx context.Context) error { _, err := migrate.Fresh(ctx, o); return err }); !errors.Is(err, migrate.ErrRefused) {
			t.Fatalf("FreshSchema public: %v", err)
		}
		o.FreshSchema = schema
		a = newApp(t, url, o)
		if err := a.run(t, func(ctx context.Context) error {
			// A table outside the migrations, referenced by another, and a
			// view go too.
			for _, s := range []string{
				`CREATE TABLE extra (id integer PRIMARY KEY)`,
				`CREATE TABLE extra_child (id integer PRIMARY KEY, extra_id integer REFERENCES extra (id))`,
				`INSERT INTO extra VALUES (1)`, `INSERT INTO extra_child VALUES (1, 1)`,
				`CREATE VIEW extra_view AS SELECT id FROM extra`,
			} {
				if _, err := db.Exec(ctx, s); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := a.app.Exec(context.Background(), "migrate:fresh", "--yes"); err != nil {
				t.Fatal(err, a.out.String())
			}
			if n := count(t, a, "SELECT count(*) FROM posts"); n != 1 {
				t.Fatalf("posts = %d", n)
			}
			if n := count(t, a, "SELECT count(*) FROM sqlite_schema WHERE name LIKE 'extra%'"); n != 0 {
				t.Fatalf("%d extra objects left", n)
			}
			if n := count(t, a, "SELECT max(id) FROM posts"); n != 1 {
				t.Fatalf("ids continue after fresh: %d", n)
			}
		}
	}
}

func TestCommandsOutput(t *testing.T) {
	a := newApp(t, newFile(t), migrate.Options{Migrations: []migrate.Migration{createPosts}, Environment: "local"})
	if err := a.app.Exec(context.Background(), "migrate"); err != nil {
		t.Fatal(err, a.out.String())
	}
	if !strings.Contains(a.out.String(), createPosts.Name) {
		t.Fatalf("output: %s", a.out.String())
	}
	a.out.Reset()
	if err := a.app.Exec(context.Background(), "migrate:status"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.out.String(), `"applied"`) {
		t.Fatalf("status: %s", a.out.String())
	}
}

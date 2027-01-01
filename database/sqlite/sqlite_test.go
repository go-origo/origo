package sqlite_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/internal/dbsuite"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/database/sqlite"
)

// slowSQL counts forever, until the context interrupts it.
const slowSQL = "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c) SELECT count(*) FROM c"

func TestSuiteFile(t *testing.T) {
	// dbtest puts each test on a new file in its TempDir.
	dbsuite.Run(t, dbsuite.Target{Driver: sqlite.Driver, URL: "sqlite:///unused/app.db?busy_timeout=2000", SlowSQL: slowSQL})
}

func TestSuiteMemory(t *testing.T) {
	dbsuite.Run(t, dbsuite.Target{Driver: sqlite.Driver, URL: sqlite.Memory, SlowSQL: slowSQL})
}

// newApp returns an app on url, closed when the test ends.
func newApp(t *testing.T, url string, maxConns int) (*core.App, *core.Command[core.NoInput, core.NoOutput], *func(context.Context) error) {
	t.Helper()
	var body func(context.Context) error
	var cmd *core.Command[core.NoInput, core.NoOutput]
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"DATABASE_URL": url}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[db.Config](cfg)
			c.Drivers = []db.Driver{sqlite.Driver}
			c.MaxConnections, c.MaxIdleConnections = maxConns, 0
		},
		Register: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, body(ctx)
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	return app, cmd, &body
}

func run(t *testing.T, cmd *core.Command[core.NoInput, core.NoOutput], body *func(context.Context) error, fn func(context.Context) error) error {
	t.Helper()
	*body = fn
	_, err := cmd.Call(context.Background(), core.NoInput{})
	return err
}

func TestURLs(t *testing.T) {
	for _, c := range []struct {
		url string
		ok  bool
	}{
		{"sqlite:///var/lib/app.db", true},
		{"sqlite://storage/app.db", true},
		{"sqlite://./app.db", true},
		{"sqlite://:memory:", true},
		{"sqlite:///a%20b/app.db?busy_timeout=100&journal_mode=delete&synchronous=normal", true},
		{"sqlite://:memory:?journal_mode=wal", true},
		{"sqlite://", false},
		{"sqlite:///app.db?busy_timeout=-1", false},
		{"sqlite:///app.db?busy_timeout=1&busy_timeout=2", false},
		{"sqlite:///app.db?journal_mode=off", false},
		{"sqlite:///app.db?synchronous=fast", false},
		{"sqlite:///app.db?_pragma=foreign_keys(0)", false},
		{"sqlite:///app.db?_txlock=deferred", false},
		{"sqlite:///app.db?hunter2=x", false},
		{"sqlite:///app.db#frag", false},
		{"sqlite:///a%zz.db", false},
		{"postgres://host/db", false},
	} {
		err := sqlite.Driver.Check(c.url)
		if (err == nil) != c.ok {
			t.Errorf("Check(%q) = %v", c.url, err)
		}
		if _, cerr := sqlite.Driver.Connect(c.url); (cerr == nil) != (err == nil) {
			t.Errorf("Connect(%q) = %v, Check %v", c.url, cerr, err)
		}
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("the error quotes the URL: %v", err)
		}
	}
}

func TestEnvCheckAndDeploy(t *testing.T) {
	var out, errOut strings.Builder
	opts := origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"DATABASE_URL": "sqlite:///app.db?hunter2=1"}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[db.Config](cfg).Drivers = []db.Driver{sqlite.Driver}
		},
	}
	if _, code := origo.Builtin(opts, []string{"env:check", "--example="}, &out, &errOut); code != 1 ||
		!strings.Contains(out.String(), "invalid URL for driver sqlite") || strings.Contains(out.String()+errOut.String(), "hunter2") {
		t.Fatalf("env:check exit %d: %s%s", code, &out, &errOut)
	}
	out.Reset()
	errOut.Reset()
	opts.Env = origo.NewEnv(map[string]string{"DATABASE_URL": sqlite.Memory, "APP_ENV": "production"})
	if _, code := origo.Builtin(opts, []string{"deploy:check"}, &out, &errOut); !strings.Contains(out.String()+errOut.String(), "in-memory SQLite") {
		t.Fatalf("deploy:check exit %d: %s%s", code, &out, &errOut)
	}
	out.Reset()
	errOut.Reset()
	opts.Env = origo.NewEnv(map[string]string{"DATABASE_URL": "sqlite:///srv/app.db?busy_timeout=10"})
	if _, code := origo.Builtin(opts, []string{"about"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "database (sqlite, sqlite:///srv/app.db)") {
		t.Fatalf("about exit %d: %s%s", code, &out, &errOut)
	}
}

func TestConnectionDefaults(t *testing.T) {
	file := func() string { return "sqlite://" + filepath.ToSlash(filepath.Join(t.TempDir(), "app.db")) }
	for _, c := range []struct {
		url, journal string
		synchronous  int64
	}{
		{file(), "wal", 1},
		{file() + "?synchronous=full", "wal", 2},
		{file() + "?journal_mode=delete", "delete", 2},
		{file() + "?journal_mode=delete&synchronous=normal", "delete", 1},
		{sqlite.Memory, "memory", 2},
	} {
		_, cmd, body := newApp(t, c.url, 2)
		err := run(t, cmd, body, func(ctx context.Context) error {
			var p struct {
				ForeignKeys int64
				BusyTimeout int64
				JournalMode string
				Synchronous int64
			}
			if err := db.SelectOne(ctx, &p, `SELECT (SELECT foreign_keys FROM pragma_foreign_keys) AS foreign_keys,
				(SELECT timeout FROM pragma_busy_timeout) AS busy_timeout,
				(SELECT journal_mode FROM pragma_journal_mode) AS journal_mode,
				(SELECT synchronous FROM pragma_synchronous) AS synchronous`); err != nil {
				return err
			}
			if p.ForeignKeys != 1 || p.BusyTimeout != 5000 ||
				p.JournalMode != c.journal || p.Synchronous != c.synchronous {
				t.Errorf("%s: pragmas %+v, want journal_mode=%s synchronous=%d", c.url, p, c.journal, c.synchronous)
			}
			// Double-quoted strings are identifiers only.
			if _, err := db.Exec(ctx, `SELECT "no_such_column"`); err == nil {
				t.Errorf("%s: a double-quoted string read as text", c.url)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestFilesArePrivate checks that a new database file and its WAL and SHM
// files are readable by their owner only, whatever the umask, and that an
// existing file keeps its mode.
func TestFilesArePrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Unix file modes")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "app.db")
	_, cmd, body := newApp(t, "sqlite://"+filepath.ToSlash(path), 2)
	err := run(t, cmd, body, func(ctx context.Context) error {
		if err := schema.Create(ctx, "secrets", func(t *schema.Blueprint) { t.ID(); t.Text("hash") }); err != nil {
			return err
		}
		// The WAL and SHM files exist while a connection is open.
		return db.Transaction(ctx, func(ctx context.Context) error {
			if err := db.Table("secrets").Insert(ctx, db.Values{"hash": "x"}); err != nil {
				return err
			}
			for _, name := range []string{"app.db", "app.db-wal", "app.db-shm"} {
				fi, err := os.Stat(filepath.Join(dir, name))
				if err != nil {
					return err
				}
				if m := fi.Mode().Perm(); m != 0o600 {
					t.Errorf("%s mode %v, want 0600", name, m)
				}
			}
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}

	shared := filepath.Join(dir, "shared.db")
	if err := os.WriteFile(shared, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o640); err != nil {
		t.Fatal(err)
	}
	_, cmd, body = newApp(t, "sqlite://"+filepath.ToSlash(shared), 1)
	if err := run(t, cmd, body, func(ctx context.Context) error { return db.Ping(ctx) }); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(shared); err != nil || fi.Mode().Perm() != 0o640 {
		t.Errorf("existing file mode %v, %v, want 0640", fi.Mode().Perm(), err)
	}
}

// TestMissingDirectory checks that the driver names the directory, which SQLite does not.
func TestMissingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "storage")
	conn, err := sqlite.Driver.Connect("sqlite://" + filepath.ToSlash(filepath.Join(dir, "app.db")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Connect(t.Context()); err == nil || !strings.Contains(err.Error(), "does not exist: "+dir) {
		t.Errorf("Connect = %v, want it to name %s", err, dir)
	}
}

// TestMemoryOutlivesIdleConnections checks that an in-memory database keeps
// its data while the pool closes every idle connection, and that two apps
// on sqlite://:memory: have databases of their own.
func TestMemoryOutlivesIdleConnections(t *testing.T) {
	_, cmd, body := newApp(t, sqlite.Memory, 2)
	_, cmd2, body2 := newApp(t, sqlite.Memory, 2)
	if err := run(t, cmd, body, func(ctx context.Context) error {
		return schema.Create(ctx, "items", func(t *schema.Blueprint) { t.ID(); t.Text("name") })
	}); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	if err := run(t, cmd, body, func(ctx context.Context) error {
		return db.Table("items").Insert(ctx, db.Values{"name": "kept"})
	}); err != nil {
		t.Fatal(err)
	}
	if err := run(t, cmd2, body2, func(ctx context.Context) error {
		_, err := db.Table("items").Count(ctx)
		return err
	}); err == nil {
		t.Fatal("the second app sees the first one's table")
	}
}

// TestBusyBeginRetries holds the write lock in one transaction while
// another waits: its BEGIN times out with a retryable SQLITE_BUSY, which
// Attempts retries until the lock is free.
func TestBusyBeginRetries(t *testing.T) {
	url := "sqlite://" + filepath.ToSlash(filepath.Join(t.TempDir(), "app.db")) + "?busy_timeout=20"
	_, cmd, body := newApp(t, url, 4)
	if err := run(t, cmd, body, func(ctx context.Context) error {
		return schema.Create(ctx, "counters", func(t *schema.Blueprint) { t.ID(); t.BigInteger("n") })
	}); err != nil {
		t.Fatal(err)
	}
	locked, release := make(chan struct{}), make(chan struct{})
	attempts := 0
	err := run(t, cmd, body, func(ctx context.Context) error {
		var wg sync.WaitGroup
		var holdErr error
		wg.Go(func() {
			holdErr = db.Transaction(ctx, func(ctx context.Context) error {
				if err := db.Table("counters").Insert(ctx, db.Values{"n": 1}); err != nil {
					return err
				}
				close(locked)
				<-release
				return nil
			})
		})
		<-locked
		// Without retries the BEGIN fails once busy_timeout passes.
		err := db.Transaction(ctx, func(context.Context) error { return nil })
		var e *db.Error
		if !errors.As(err, &e) || e.SQLState != "40001" {
			t.Errorf("busy BEGIN = %v", err)
		}
		time.AfterFunc(50*time.Millisecond, func() { close(release) })
		err = db.Transaction(ctx, func(ctx context.Context) error {
			attempts++
			return db.Table("counters").Insert(ctx, db.Values{"n": 2})
		}, db.Attempts(100))
		wg.Wait()
		return errors.Join(err, holdErr)
	})
	if err != nil || attempts != 1 {
		t.Fatalf("err %v, attempts %d", err, attempts)
	}
}

func TestCreateIndexConcurrentlyUnsupported(t *testing.T) {
	_, cmd, body := newApp(t, sqlite.Memory, 2)
	err := run(t, cmd, body, func(ctx context.Context) error {
		if err := schema.Create(ctx, "items", func(t *schema.Blueprint) { t.ID(); t.Text("name") }); err != nil {
			return err
		}
		return schema.CreateIndexConcurrently(ctx, "items", false, "name")
	})
	if !errors.Is(err, db.ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
}

// TestConcurrentFirstOpens opens a new file from many connections at once,
// as two migration runners or a cold pool do: the switch to WAL that the
// first ones race on must not fail any of them.
func TestConcurrentFirstOpens(t *testing.T) {
	for range 20 {
		c, err := sqlite.Driver.Connect("sqlite://" + filepath.ToSlash(filepath.Join(t.TempDir(), "app.db")))
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				conn, err := c.Connect(t.Context())
				if err != nil {
					t.Error(err)
					return
				}
				_ = conn.Close()
			})
		}
		wg.Wait()
	}
}

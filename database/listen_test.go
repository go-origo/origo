package db_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/internal/observe"
	"github.com/go-origo/origo/internal/observetest"
)

func Example_queryListener() {
	origo.Run(origo.Options[core.App]{
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[db.Config](cfg).QueryListener = func(ctx context.Context, q db.ExecutedQuery) {
				if q.Duration > 200*time.Millisecond {
					slog.WarnContext(ctx, "slow query", "sql", q.SQL, "took", q.Duration)
				}
			}
		},
	})
}

type observerConfig struct{ Recorder *observetest.Recorder }

// observerModule observes the apps that give it a recorder.
var _ = origo.Register(origo.Module[observerConfig, observerConfig]{
	Name:  "dbobserver",
	Start: func(c observerConfig) (observerConfig, error) { return c, nil },
	Observe: func(c observerConfig) observe.Observer {
		if c.Recorder == nil {
			return nil
		}
		return c.Recorder
	},
})

// captureLog makes a text logger of level slog's default until the test ends.
func captureLog(t *testing.T, level slog.Level) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: level})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &out
}

// listen appends the SQL the listener gets to *got.
func listen(got *[]string) func(*db.Config) {
	return func(c *db.Config) {
		c.QueryListener = func(_ context.Context, q db.ExecutedQuery) { *got = append(*got, q.SQL) }
	}
}

func wantSQL(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestQueryListener(t *testing.T) {
	var got []db.ExecutedQuery
	rec := &recorder{}
	h := newHarness(t, rec, func(c *db.Config) {
		c.Connections = map[string]string{"reporting": "fake://h/reports"}
		c.QueryListener = func(_ context.Context, q db.ExecutedQuery) { got = append(got, q) }
	})
	err := h.run(func(ctx context.Context) error {
		if _, err := db.Exec(ctx, "DELETE FROM posts WHERE title = $1", "secret"); err != nil {
			return err
		}
		var rows []string
		return db.Select(db.Connection(ctx, "reporting"), &rows, "SELECT x")
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []db.ExecutedQuery{
		{SQL: "DELETE FROM posts WHERE title = $1", Dialect: db.Postgres, Connection: "default"},
		{SQL: "SELECT x", Dialect: db.Postgres, Connection: "reporting"},
	}
	for i := range got {
		if got[i].Duration <= 0 {
			t.Errorf("%s took %v", got[i].SQL, got[i].Duration)
		}
		got[i].Duration = 0
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// The duration covers the time the caller takes to read the rows.
func TestQueryListenerRunsWhenTheRowsClose(t *testing.T) {
	rec := postsRecorder(postRow(1, "a"), postRow(2, "b"))
	var took []time.Duration
	h := newHarness(t, rec, func(c *db.Config) {
		c.QueryListener = func(_ context.Context, q db.ExecutedQuery) {
			if rec.openRows != 0 {
				t.Error("the rows are open")
			}
			took = append(took, q.Duration)
		}
	})
	err := h.run(func(ctx context.Context) error {
		for _, err := range model.Query[Post]().Cursor(ctx) {
			if err != nil {
				return err
			}
			time.Sleep(5 * time.Millisecond)
			break
		}
		return nil
	})
	if err != nil || len(took) != 1 || took[0] < 5*time.Millisecond {
		t.Errorf("durations %v, error %v", took, err)
	}
}

func TestQueryListenerQueries(t *testing.T) {
	var got []string
	h := newHarness(t, &recorder{}, func(c *db.Config) {
		c.MaxConnections = 2 // for the query after the begin
		c.QueryListener = func(ctx context.Context, q db.ExecutedQuery) {
			got = append(got, q.SQL)
			if _, err := db.Exec(ctx, "INSERT INTO log VALUES ($1)", q.SQL); err != nil {
				t.Errorf("after %s: %v", q.SQL, err)
			}
		}
	})
	if err := h.run(func(ctx context.Context) error {
		return db.Transaction(ctx, func(ctx context.Context) error {
			_, err := db.Exec(ctx, "DELETE FROM posts")
			return err
		})
	}); err != nil {
		t.Fatal(err)
	}
	wantSQL(t, got, "begin", "DELETE FROM posts", "commit")
	wantSQL(t, h.rec.statements(), "BEGIN", "INSERT INTO log VALUES ($1)", "DELETE FROM posts", "INSERT INTO log VALUES ($1)", "COMMIT", "INSERT INTO log VALUES ($1)")
}

func TestFailedStatements(t *testing.T) {
	out := captureLog(t, slog.LevelDebug)
	boom := errors.New("driver detail with secret")
	rec := &recorder{
		exec: func(sql string, _ []driver.Value) (int64, error) {
			switch {
			case strings.HasPrefix(sql, "INSERT"):
				return 0, &sqlStateErr{"23505"}
			case sql == "COMMIT", strings.HasPrefix(sql, "RELEASE"):
				return 0, boom
			}
			return 1, nil
		},
		query: func(sql string, _ []driver.Value) ([]string, [][]driver.Value, error) {
			if sql == "SELECT bad" {
				return nil, nil, boom
			}
			return []string{"x"}, [][]driver.Value{{"text"}}, nil
		},
	}
	var got []string
	observed := &observetest.Recorder{}
	h := newObservedHarness(t, rec, observed, func(c *db.Config) {
		c.QueryListener = func(_ context.Context, q db.ExecutedQuery) {
			if q.ErrorClass != "" {
				q.SQL += ": " + q.ErrorClass
			}
			got = append(got, q.SQL)
		}
	})
	_ = h.run(func(ctx context.Context) error {
		if _, err := db.Exec(ctx, "INSERT INTO posts VALUES ($1)", "secret"); !errors.Is(err, db.ErrConflict) {
			t.Errorf("insert: %v", err)
		}
		var numbers []int
		if err := db.Select(ctx, &numbers, "SELECT bad"); err == nil {
			t.Error("no error of the query")
		}
		if err := db.Select(ctx, &numbers, "SELECT text"); err == nil {
			t.Error("no error of the scan")
		}
		err := db.Transaction(ctx, func(ctx context.Context) error {
			return db.Transaction(ctx, func(context.Context) error { return nil })
		})
		if !errors.Is(err, boom) {
			t.Errorf("savepoint: %v", err)
		}
		if err := db.Transaction(ctx, func(context.Context) error { return nil }); !errors.Is(err, boom) {
			t.Errorf("commit: %v", err)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := db.Exec(canceled, "DELETE FROM posts"); !errors.Is(err, context.Canceled) {
			t.Errorf("canceled: %v", err)
		}
		return nil
	})
	want := []string{
		"INSERT INTO posts VALUES ($1): SQLSTATE 23505",
		"SELECT bad: database error",
		"SELECT text: database error",
		"begin", "SAVEPOINT origo_sp_1", "RELEASE SAVEPOINT origo_sp_1: database error", "rollback",
		"begin", "commit: database error",
		"DELETE FROM posts: canceled",
	}
	wantSQL(t, classes(out), want...)
	wantSQL(t, got, want...)
	lines := strings.Join(observed.Take(), "\n")
	if want := `< query INSERT sql=INSERT INTO posts VALUES ($1) dialect=postgres connection=default error="db: conflict: the statement failed (SQLSTATE 23505)"`; !strings.Contains(lines, want) {
		t.Errorf("no %s in:\n%s", want, lines)
	}
	if n := strings.Count(lines, "error="); n != 6 {
		t.Errorf("%d errors reached the observer, want 6:\n%s", n, lines)
	}
	if strings.Contains(out.String()+lines, "secret") {
		t.Errorf("a value or the driver's message leaked:\n%s\n%s", out, lines)
	}
}

// newObservedHarness is newHarness with an observer.
func newObservedHarness(t *testing.T, rec *recorder, observed *observetest.Recorder, configure func(*db.Config)) *harness {
	t.Helper()
	h := &harness{t: t, rec: rec}
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"DATABASE_URL": "fake://host/db"}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[db.Config](cfg)
			c.Drivers = []db.Driver{fakeDriver(rec)}
			configure(c)
			origo.Section[observerConfig](cfg).Recorder = observed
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
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	return h
}

var queryLine = regexp.MustCompile(`level=DEBUG msg=query sql=("(?:[^"\\]|\\.)*"|\S+) duration_ms=[0-9.e-]+ dialect=postgres(?: error=("[^"]*"|\S+))?$`)

// classes returns "sql" or "sql: class" of each line of the log.
func classes(out *bytes.Buffer) []string {
	var got []string
	for line := range strings.Lines(out.String()) {
		m := queryLine.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			got = append(got, "unexpected line "+line)
			continue
		}
		s := strings.Trim(m[1], `"`)
		if m[2] != "" {
			s += ": " + strings.Trim(m[2], `"`)
		}
		got = append(got, s)
	}
	return got
}

func TestQueryLogNeedsTheDebugLevel(t *testing.T) {
	out := captureLog(t, slog.LevelInfo)
	h := newHarness(t, &recorder{}, nil)
	if err := h.run(func(ctx context.Context) error {
		_, err := db.Exec(ctx, "DELETE FROM posts")
		return err
	}); err != nil || out.Len() > 0 {
		t.Errorf("logged %q, error %v", out, err)
	}
}

// A canceled transaction was rolled back by database/sql, which is no statement
// of the app.
func TestCanceledTransactionReportsNoRollback(t *testing.T) {
	var got []string
	h := newHarness(t, &recorder{}, listen(&got))
	err := h.run(func(ctx context.Context) error {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		return db.Transaction(ctx, func(context.Context) error {
			cancel()
			return nil
		})
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error %v", err)
	}
	wantSQL(t, got, "begin")
}

// A panic in the listener passes through, and neither leaks the connection nor
// loses the work that waits for the commit.
func TestQueryListenerPanics(t *testing.T) {
	for _, at := range []string{"begin", "DELETE FROM posts", "SAVEPOINT origo_sp_1", "commit"} {
		t.Run(at, func(t *testing.T) {
			armed := true
			h := newHarness(t, &recorder{}, func(c *db.Config) { // one connection
				c.QueryListener = func(_ context.Context, q db.ExecutedQuery) {
					if armed && q.SQL == at {
						panic("listener")
					}
				}
			})
			committed := false
			err := h.run(func(ctx context.Context) error {
				func() {
					defer func() {
						if p := recover(); p != "listener" {
							t.Errorf("recovered %v", p)
						}
					}()
					_ = db.Transaction(ctx, func(ctx context.Context) error {
						if err := db.AfterCommit(ctx, func(context.Context) error { committed = true; return nil }); err != nil {
							return err
						}
						if _, err := db.Exec(ctx, "DELETE FROM posts"); err != nil {
							return err
						}
						return db.Transaction(ctx, func(context.Context) error { return nil })
					})
				}()
				armed = false
				ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				_, err := db.Exec(ctx, "SELECT 1")
				return err
			})
			if err != nil || committed != (at == "commit") {
				t.Errorf("error %v, committed %v", err, committed)
			}
		})
	}
}

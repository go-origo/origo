package db_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
)

func newApp(env map[string]string, configure func(*db.Config)) (*core.App, error) {
	return origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(env),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			if configure != nil {
				configure(origo.Section[db.Config](cfg))
			}
		},
	})
}

func TestStartupErrors(t *testing.T) { // DB-004
	rec := &recorder{}
	for name, tc := range map[string]struct {
		env  map[string]string
		cfg  func(*db.Config)
		want string
	}{
		"url without driver":  {map[string]string{"DATABASE_URL": "fake://u:hunter2@h/d"}, nil, `no driver accepts the URL scheme "fake"`},
		"driver not imported": {map[string]string{"DATABASE_URL": "postgresql://u:hunter2@h/d"}, nil, `_ "github.com/go-origo/origo/database/postgres"`},
		"empty env url":       {map[string]string{"DATABASE_URL": ""}, nil, "set but empty"},
		"bad dsn":             {map[string]string{"DATABASE_URL": "fake://u:hunter2@bad/d"}, func(c *db.Config) { c.Drivers = []db.Driver{fakeDriver(rec)} }, "invalid URL for driver fake"},
		"no scheme":           {map[string]string{"DATABASE_URL": "u:hunter2@h"}, func(c *db.Config) { c.Drivers = []db.Driver{fakeDriver(rec)} }, "no valid scheme"},
		"idle above open":     {nil, func(c *db.Config) { c.MaxIdleConnections = 20 }, "MaxIdleConnections"},
		"zero open":           {map[string]string{"DATABASE_MAX_CONNECTIONS": "0"}, nil, "MaxConnections"},
		"negative lifetime":   {map[string]string{"DATABASE_MAX_LIFETIME": "-1s"}, nil, "negative"},
		"conflicting drivers": {map[string]string{"DATABASE_URL": "fake://h"}, func(c *db.Config) {
			other := fakeDriver(rec)
			other.Name = "other"
			c.Drivers = []db.Driver{fakeDriver(rec), other}
		}, "both accept"},
		"same-name drivers": {map[string]string{"DATABASE_URL": "fake://h"}, func(c *db.Config) { // M6
			c.Drivers = []db.Driver{fakeDriver(rec), fakeDriver(rec)}
		}, "both accept"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := newApp(tc.env, tc.cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("New = %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "hunter2") {
				t.Fatalf("error leaks the URL: %v", err)
			}
		})
	}
	if n := len(rec.statements()); n != 0 || rec.conns != 0 {
		t.Fatalf("startup touched the database: %d statements, %d conns", n, rec.conns)
	}
}

func TestDormantAndOutsideInvocation(t *testing.T) {
	var cmd *core.Command[core.NoInput, core.NoOutput]
	var got error
	_, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(nil),
		Register: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				_, got = db.Exec(ctx, "SELECT 1")
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = cmd.Call(t.Context(), core.NoInput{})
	if !errors.Is(got, db.ErrNotConfigured) {
		t.Fatalf("dormant = %v", got)
	}
	if _, err := db.Exec(context.Background(), "SELECT 1"); !errors.Is(err, db.ErrNotConfigured) {
		t.Fatalf("outside invocation = %v", err)
	}
}

func TestTwoAppsIsolated(t *testing.T) { // DB-003
	r1, r2 := &recorder{}, &recorder{}
	h1, h2 := newHarness(t, r1, nil), newHarness(t, r2, nil)
	_ = h1.run(func(ctx context.Context) error { _, err := db.Exec(ctx, "ONE"); return err })
	_ = h2.run(func(ctx context.Context) error { _, err := db.Exec(ctx, "TWO"); return err })
	if a, b := r1.statements(), r2.statements(); len(a) != 1 || a[0] != "ONE" || len(b) != 1 || b[0] != "TWO" {
		t.Fatalf("apps mixed: %q %q", a, b)
	}
}

type summary struct {
	ID    int64
	Title string
	Note  *string
	Data  []byte
	When  time.Time `db:"created"`
	Skip  string    `db:"-"`
}

func TestSelectMapping(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	buf := []byte("first")
	rec := &recorder{query: func(string, []driver.Value) ([]string, [][]driver.Value, error) {
		return []string{"id", "title", "note", "data", "created"}, [][]driver.Value{
			{int64(1), "a", nil, buf, now},
			{int64(2), "b", "n", buf, now},
		}, nil
	}}
	h := newHarness(t, rec, nil)
	var rows []summary
	err := h.run(func(ctx context.Context) error {
		return db.Select(ctx, &rows, "SELECT id, title, note, data, created FROM posts WHERE published = $1", true)
	})
	if err != nil {
		t.Fatal(err)
	}
	copy(buf, "XXXXX") // DB-006: scanned bytes are owned
	if len(rows) != 2 || rows[0].Note != nil || *rows[1].Note != "n" || string(rows[0].Data) != "first" || !rows[1].When.Equal(now) {
		t.Fatalf("rows = %+v", rows)
	}
	var one summary
	if err := h.run(func(ctx context.Context) error { return db.SelectOne(ctx, &one, "SELECT ...") }); err != nil || one.ID != 1 {
		t.Fatalf("SelectOne = %+v, %v", one, err)
	}
	if rec.openRows != 0 {
		t.Fatalf("%d rows left open", rec.openRows)
	}
}

func TestSelectEmptyAndErrors(t *testing.T) {
	cols, data := []string{"x"}, [][]driver.Value(nil)
	rec := &recorder{query: func(string, []driver.Value) ([]string, [][]driver.Value, error) { return cols, data, nil }}
	h := newHarness(t, rec, nil)
	rows := []int64{9}
	if err := h.run(func(ctx context.Context) error { return db.Select(ctx, &rows, "Q") }); err != nil || rows == nil || len(rows) != 0 {
		t.Fatalf("empty Select = %#v, %v", rows, err)
	}
	var one int64
	err := h.run(func(ctx context.Context) error { return db.SelectOne(ctx, &one, "Q") })
	if !errors.Is(err, db.ErrNotFound) || !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("no row = %v", err)
	}

	// DB-005: NULL into a non-nullable int fails, nothing is published, rows close.
	data = [][]driver.Value{{int64(1)}, {nil}}
	rows = []int64{9}
	err = h.run(func(ctx context.Context) error { return db.Select(ctx, &rows, "Q") })
	if err == nil || len(rows) != 1 || rows[0] != 9 || rec.openRows != 0 {
		t.Fatalf("NULL scan = %v, rows %v, open %d", err, rows, rec.openRows)
	}

	cols, data = []string{"id", "unknown"}, [][]driver.Value{{int64(1), "x"}}
	var s []summary
	if err := h.run(func(ctx context.Context) error { return db.Select(ctx, &s, "Q") }); !errors.Is(err, db.ErrUnknownColumn) {
		t.Fatalf("unmapped column = %v", err)
	}
	cols = []string{"id", "id"}
	if err := h.run(func(ctx context.Context) error { return db.Select(ctx, &s, "Q") }); !errors.Is(err, db.ErrInvalidQuery) {
		t.Fatalf("duplicate column = %v", err)
	}
}

func TestClosedApp(t *testing.T) {
	rec := &recorder{}
	h := newHarness(t, rec, nil)
	if err := h.app.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := h.run(func(ctx context.Context) error { _, err := db.Exec(ctx, "Q"); return err }); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("after Close = %v", err)
	}
}

func TestEnvCheckReportsWhatStartRejects(t *testing.T) {
	connects := 0
	drv := fakeDriver(&recorder{})
	connect := drv.Connect
	drv.Connect = func(url string) (driver.Connector, error) {
		connects++
		return connect(url)
	}
	var out, errOut strings.Builder
	_, code := origo.Builtin[core.App](origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"DATABASE_URL": "fake://u:hunter2@h/d", "DATABASE_MAX_CONNECTIONS": "0"}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[db.Config](cfg).Drivers = []db.Driver{drv}
		},
	}, []string{"env:check", "--example="}, &out, &errOut)
	if code != 1 || !strings.Contains(out.String(), "origo: database: MaxConnections must be at least 1") {
		t.Fatalf("exit %d: %s%s", code, &out, &errOut)
	}
	if connects != 0 || strings.Contains(out.String(), "hunter2") {
		t.Fatalf("env:check connected %d times or leaked the URL: %s", connects, &out)
	}
}

func TestAboutNamesDriverWithoutSecrets(t *testing.T) {
	for env, want := range map[string]string{
		"fake://user:hunter2@host:5432/app?password=hunter2": "database (fake, fake://host:5432/app)",
		"": "database (not configured)",
	} {
		vars := map[string]string{}
		if env != "" {
			vars["DATABASE_URL"] = env
		}
		var out, errOut strings.Builder
		_, code := origo.Builtin[core.App](origo.Options[core.App]{
			Env: origo.NewEnv(vars),
			Configure: func(cfg *origo.Config, _ *origo.Env) {
				if env != "" {
					origo.Section[db.Config](cfg).Drivers = []db.Driver{fakeDriver(&recorder{})}
				}
			},
		}, []string{"about"}, &out, &errOut)
		if code != 0 || !strings.Contains(out.String(), want) || strings.Contains(out.String(), "hunter2") {
			t.Errorf("DATABASE_URL=%q: exit %d: %s%s", env, code, &out, &errOut)
		}
	}
}

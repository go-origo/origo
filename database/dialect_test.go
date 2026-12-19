package db_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
)

// TestSQLiteText covers the statements Stmt.Text rewrites for SQLite; the
// others run as compiled, as TestCompilerShapes shows.
func TestSQLiteText(t *testing.T) {
	var n []int64
	for name, tc := range map[string]struct {
		run  func(ctx context.Context) error
		want []string
	}{
		"offset without limit": {func(ctx context.Context) error {
			return db.Table("posts").Where(db.Eq("a", 1)).Offset(3).Get(ctx, &n)
		}, []string{`SELECT * FROM "posts" WHERE "a" = $1 LIMIT -1 OFFSET $2`}},
		"limit and offset": {func(ctx context.Context) error {
			return db.Table("posts").Limit(2).Offset(3).Get(ctx, &n)
		}, []string{`SELECT * FROM "posts" LIMIT $1 OFFSET $2`}},
		"exists with offset": {func(ctx context.Context) error {
			_, err := db.Table("posts").Offset(1).Exists(ctx)
			return err
		}, []string{`SELECT EXISTS (SELECT 1 FROM "posts" LIMIT -1 OFFSET $1)`}},
		"locks are dropped": {func(ctx context.Context) error {
			return db.Transaction(ctx, func(ctx context.Context) error {
				if err := db.Table("jobs").Where(db.Eq("state", "new")).ForUpdate().SkipLocked().Limit(1).Get(ctx, &n); err != nil {
					return err
				}
				return db.Table("jobs").ForShare().Offset(2).Get(ctx, &n)
			})
		}, []string{`BEGIN`, `SELECT * FROM "jobs" WHERE "state" = $1 LIMIT $2`, `SELECT * FROM "jobs" LIMIT -1 OFFSET $1`, `COMMIT`}},
	} {
		t.Run(name, func(t *testing.T) {
			rec := &recorder{query: func(string, []driver.Value) ([]string, [][]driver.Value, error) {
				return []string{"n"}, [][]driver.Value{{int64(1)}}, nil
			}}
			h := newHarness(t, rec, func(c *db.Config) { c.Drivers[0].Dialect = db.SQLite })
			if err := h.run(tc.run); err != nil {
				t.Fatal(err)
			}
			if got := rec.statements(); !slices.Equal(got, tc.want) {
				t.Fatalf("SQL = %q\nwant  %q", got, tc.want)
			}
		})
	}
}

func TestDialectOf(t *testing.T) {
	if _, err := db.DialectOf(context.Background()); err == nil {
		t.Fatal("DialectOf outside an app = nil error")
	}
	for _, want := range []db.Dialect{db.Postgres, db.SQLite} {
		h := newHarness(t, &recorder{}, func(c *db.Config) { c.Drivers[0].Dialect = want })
		var got db.Dialect
		if err := h.run(func(ctx context.Context) (err error) { got, err = db.DialectOf(ctx); return err }); err != nil || got != want {
			t.Errorf("DialectOf = %v, %v, want %v", got, err, want)
		}
	}
}

func TestDriverCheckFailsStartup(t *testing.T) {
	drv := fakeDriver(&recorder{})
	drv.Check = func(url string) error { return errors.New("bad " + url) }
	_, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"DATABASE_URL": "fake://user:hunter2@host/db"}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[db.Config](cfg).Drivers = []db.Driver{drv}
		},
	})
	if err == nil || !strings.Contains(err.Error(), "invalid URL for driver fake") || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("New = %v, want an invalid URL error that does not quote it", err)
	}
}

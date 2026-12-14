package db_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	db "github.com/go-origo/origo/database"
)

func TestGoldenSelect(t *testing.T) { // DB-013
	rec := &recorder{query: func(string, []driver.Value) ([]string, [][]driver.Value, error) {
		return []string{"id"}, [][]driver.Value{{int64(1)}, {int64(2)}}, nil
	}}
	h := newHarness(t, rec, nil)
	var ids []int64
	err := h.run(func(ctx context.Context) error {
		return db.Table("posts").Select("id").
			Where(db.Eq("published", true), db.Or(db.GT("votes", 100), db.IsNull("hidden_at"))).
			OrderByDesc("id").Limit(10).Get(ctx, &ids)
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `SELECT "id" FROM "posts" WHERE "published" = $1 AND ("votes" > $2 OR "hidden_at" IS NULL) ORDER BY "id" DESC LIMIT $3`
	if got := rec.statements(); len(got) != 1 || got[0] != want {
		t.Fatalf("SQL = %q\nwant  %q", got, want)
	}
	if args := rec.lastArgs(); !reflect.DeepEqual(args, []any{true, int64(100), int64(10)}) {
		t.Fatalf("args = %#v", args)
	}
	if !reflect.DeepEqual(ids, []int64{1, 2}) {
		t.Fatalf("ids = %v", ids)
	}
}

func TestGoldenUpdate(t *testing.T) { // DB-014
	rec := &recorder{}
	h := newHarness(t, rec, nil)
	var n int64
	err := h.run(func(ctx context.Context) (err error) {
		n, err = db.Table("posts").Where(db.Eq("id", 7)).Update(ctx, db.Values{"title": "t", "body": "b"})
		return err
	})
	if err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if got, want := rec.statements()[0], `UPDATE "posts" SET "body" = $1, "title" = $2 WHERE "id" = $3`; got != want {
		t.Fatalf("SQL = %q", got)
	}
	if args := rec.lastArgs(); !reflect.DeepEqual(args, []any{"b", "t", int64(7)}) {
		t.Fatalf("args = %#v", args)
	}
}

// compiled renders q through a recording app and returns SQL and args.
func compiled(t *testing.T, run func(ctx context.Context) error) (string, []any) {
	t.Helper()
	rec := &recorder{query: func(string, []driver.Value) ([]string, [][]driver.Value, error) {
		return []string{"n"}, [][]driver.Value{{int64(1)}}, nil
	}}
	h := newHarness(t, rec, nil)
	if err := h.run(run); err != nil {
		t.Fatal(err)
	}
	return rec.statements()[0], rec.lastArgs()
}

func TestCompilerShapes(t *testing.T) {
	var n []int64
	for name, tc := range map[string]struct {
		run  func(ctx context.Context) error
		sql  string
		args []any
	}{
		"in and between": {func(ctx context.Context) error {
			return db.Table("s.posts").Where(db.In("id", []int64{1, 2, 3}...), db.NotBetween("votes", 1, 5)).Get(ctx, &n)
		}, `SELECT * FROM "s"."posts" WHERE "id" IN ($1, $2, $3) AND "votes" NOT BETWEEN $4 AND $5`, []any{int64(1), int64(2), int64(3), int64(1), int64(5)}},
		"not and column": {func(ctx context.Context) error {
			return db.Table("posts").Where(db.Not(db.Or(db.Eq("a", 1), db.Eq("b", db.Col("posts.c"))))).Get(ctx, &n)
		}, `SELECT * FROM "posts" WHERE NOT ("a" = $1 OR "b" = "posts"."c")`, []any{int64(1)}},
		"literal search": {func(ctx context.Context) error {
			return db.Table("posts").Where(db.Contains("title", `50%_\x`), db.Like("slug", "a%")).Get(ctx, &n)
		}, `SELECT * FROM "posts" WHERE "title" LIKE $1 ESCAPE '\' AND "slug" LIKE $2 ESCAPE '\'`, []any{`%50\%\_\\x%`, "a%"}},
		"reserved words": {func(ctx context.Context) error {
			return db.Table("order").Select("select", "from").Where(db.Eq("where", 1)).Offset(3).Get(ctx, &n)
		}, `SELECT "select", "from" FROM "order" WHERE "where" = $1 OFFSET $2`, []any{int64(1), int64(3)}},
		"lock": {func(ctx context.Context) error {
			return db.Transaction(ctx, func(ctx context.Context) error {
				return db.Table("jobs").Where(db.Eq("state", "new")).ForUpdate().SkipLocked().Limit(1).Get(ctx, &n)
			})
		}, `BEGIN`, nil},
		"count": {func(ctx context.Context) error {
			_, err := db.Table("posts").Select("id").Where(db.Eq("a", 1)).OrderBy("id").Limit(3).Count(ctx)
			return err
		}, `SELECT COUNT(*) FROM "posts" WHERE "a" = $1`, []any{int64(1)}},
		"exists": {func(ctx context.Context) error {
			_, err := db.Table("posts").Where(db.Eq("a", 1)).Limit(3).Offset(1).Exists(ctx)
			return err
		}, `SELECT EXISTS (SELECT 1 FROM "posts" WHERE "a" = $1 LIMIT $2 OFFSET $3)`, []any{int64(1), int64(3), int64(1)}},
		"first keeps limit zero": {func(ctx context.Context) error {
			var x int64
			return db.Table("posts").Limit(0).First(ctx, &x)
		}, `SELECT * FROM "posts" LIMIT $1`, []any{int64(0)}},
		"insert": {func(ctx context.Context) error {
			return db.Table("posts").Insert(ctx, db.Values{"title": "x", "body": nil})
		}, `INSERT INTO "posts" ("body", "title") VALUES ($1, $2)`, []any{nil, "x"}},
		"increment": {func(ctx context.Context) error {
			_, err := db.Table("posts").Where(db.Eq("id", 1)).Decrement(ctx, "votes", 2)
			return err
		}, `UPDATE "posts" SET "votes" = "votes" + $1 WHERE "id" = $2`, []any{int64(-2), int64(1)}},
		"delete global": {func(ctx context.Context) error {
			_, err := db.Table("posts").AllowGlobal().Delete(ctx)
			return err
		}, `DELETE FROM "posts"`, []any{}},
	} {
		t.Run(name, func(t *testing.T) {
			sql, args := compiled(t, tc.run)
			if sql != tc.sql {
				t.Fatalf("SQL = %s\nwant  %s", sql, tc.sql)
			}
			if tc.args != nil && !reflect.DeepEqual(args, tc.args) {
				t.Fatalf("args = %#v, want %#v", args, tc.args)
			}
		})
	}
}

func TestScalarChangeKeepsSQL(t *testing.T) {
	var n []int64
	a, _ := compiled(t, func(ctx context.Context) error { return db.Table("p").Where(db.Eq("a", 1)).Get(ctx, &n) })
	b, _ := compiled(t, func(ctx context.Context) error { return db.Table("p").Where(db.Eq("a", 99)).Get(ctx, &n) })
	if a != b {
		t.Fatalf("%q != %q", a, b)
	}
}

// TestStructuralErrorsRunNoSQL covers DB-015..019: local validation fails
// before any statement, including BEGIN.
func TestStructuralErrorsRunNoSQL(t *testing.T) {
	var rows []int64
	var one int64
	for name, tc := range map[string]struct {
		run  func(ctx context.Context) error
		want error
	}{
		"zero predicate in Or": {func(ctx context.Context) error {
			return db.Table("p").Where(db.Or(db.Eq("a", 1), db.Predicate{})).Get(ctx, &rows)
		}, db.ErrInvalidPredicate},
		"empty NotIn": {func(ctx context.Context) error {
			return db.Table("p").Where(db.NotIn("id", []int64{}...)).Get(ctx, &rows)
		}, db.ErrInvalidPredicate},
		"nil in In": {func(ctx context.Context) error {
			return db.Table("p").Where(db.In[*int]("id", nil)).Get(ctx, &rows)
		}, db.ErrInvalidPredicate},
		"nil value": {func(ctx context.Context) error {
			return db.Table("p").Where(db.Eq("a", nil)).Get(ctx, &rows)
		}, db.ErrInvalidPredicate},
		"typed nil": {func(ctx context.Context) error {
			return db.Table("p").Where(db.Eq("a", (*int)(nil))).Get(ctx, &rows)
		}, db.ErrInvalidPredicate},
		"whitespace column": {func(ctx context.Context) error {
			return db.Table("p").Where(db.Eq("a b", 1)).Get(ctx, &rows)
		}, db.ErrInvalidIdentifier},
		"injection in order": {func(ctx context.Context) error {
			return db.Table("p").OrderBy(`id; DROP TABLE p--`).Get(ctx, &rows)
		}, db.ErrInvalidIdentifier},
		"quote in table": {func(ctx context.Context) error {
			return db.Table(`p"x`).Get(ctx, &rows)
		}, db.ErrInvalidIdentifier},
		"wildcard": {func(ctx context.Context) error {
			return db.Table("p").Select("*").Get(ctx, &rows)
		}, db.ErrInvalidIdentifier},
		"foreign qualifier": {func(ctx context.Context) error {
			return db.Table("p").Where(db.Eq("users.id", 1)).Get(ctx, &rows)
		}, db.ErrUnknownColumn},
		"delete without where": {func(ctx context.Context) error {
			_, err := db.Table("p").Delete(ctx)
			return err
		}, db.ErrMissingWhere},
		"update without where": {func(ctx context.Context) error {
			_, err := db.Table("p").Update(ctx, db.Values{"a": 1})
			return err
		}, db.ErrMissingWhere},
		"invalid predicate plus AllowGlobal": {func(ctx context.Context) error {
			_, err := db.Table("p").Where(db.In[int]("id")).AllowGlobal().Delete(ctx)
			return err
		}, db.ErrInvalidPredicate},
		"empty Where": {func(ctx context.Context) error {
			_, err := db.Table("p").Where().AllowGlobal().Delete(ctx)
			return err
		}, db.ErrInvalidPredicate},
		"empty values": {func(ctx context.Context) error {
			return db.Table("p").Insert(ctx, db.Values{})
		}, db.ErrInvalidQuery},
		"bad value key": {func(ctx context.Context) error {
			return db.Table("p").Insert(ctx, db.Values{"a=1;--": 1})
		}, db.ErrInvalidIdentifier},
		"filter on insert": {func(ctx context.Context) error {
			return db.Table("p").Where(db.Eq("a", 1)).Insert(ctx, db.Values{"a": 1})
		}, db.ErrInvalidQuery},
		"order on update": {func(ctx context.Context) error {
			_, err := db.Table("p").Where(db.Eq("a", 1)).OrderBy("a").Update(ctx, db.Values{"a": 2})
			return err
		}, db.ErrInvalidQuery},
		"negative limit": {func(ctx context.Context) error {
			return db.Table("p").Limit(-1).Get(ctx, &rows)
		}, db.ErrInvalidQuery},
		"lock conflict": {func(ctx context.Context) error {
			return db.Table("p").ForUpdate().ForShare().Get(ctx, &rows)
		}, db.ErrInvalidQuery},
		"skip locked alone": {func(ctx context.Context) error {
			return db.Table("p").SkipLocked().Get(ctx, &rows)
		}, db.ErrInvalidQuery},
		"lock outside tx": {func(ctx context.Context) error {
			return db.Table("p").ForUpdate().Get(ctx, &rows)
		}, db.ErrInvalidQuery},
		"sole hides duplicates": {func(ctx context.Context) error {
			return db.Table("p").Limit(1).Sole(ctx, &one)
		}, db.ErrInvalidQuery},
		"count with lock": {func(ctx context.Context) error {
			_, err := db.Table("p").ForUpdate().Count(ctx)
			return err
		}, db.ErrInvalidQuery},
		"nil destination": {func(ctx context.Context) error {
			return db.Table("p").Get(ctx, nil)
		}, db.ErrInvalidQuery},
		"invalid predicate under Not": {func(ctx context.Context) error {
			return db.Table("p").Where(db.Not(db.Eq("", 1))).Get(ctx, &rows)
		}, db.ErrInvalidIdentifier},
		"empty And": {func(ctx context.Context) error {
			return db.Table("p").Where(db.And()).Get(ctx, &rows)
		}, db.ErrInvalidPredicate},
		"nested tx with options": {func(ctx context.Context) error {
			return db.Transaction(ctx, func(ctx context.Context) error {
				return db.Transaction(ctx, func(context.Context) error { return nil }, db.Attempts(2))
			})
		}, db.ErrInvalidQuery},
		"bad attempts": {func(ctx context.Context) error {
			return db.Transaction(ctx, func(context.Context) error { return nil }, db.Attempts(0))
		}, db.ErrInvalidQuery},
	} {
		t.Run(name, func(t *testing.T) {
			rec := &recorder{}
			h := newHarness(t, rec, nil)
			err := h.run(tc.run)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			stmts := rec.statements()
			if name == "nested tx with options" {
				stmts = slicesWithout(stmts, "BEGIN", "ROLLBACK")
			}
			if len(stmts) != 0 {
				t.Fatalf("statements = %q, want none", stmts)
			}
		})
	}
}

func slicesWithout(s []string, drop ...string) []string {
	var out []string
	for _, x := range s {
		keep := true
		for _, d := range drop {
			keep = keep && x != d
		}
		if keep {
			out = append(out, x)
		}
	}
	return out
}

func TestDeepPredicate(t *testing.T) {
	p := db.Eq("a", 1)
	for range 63 {
		p = db.And(p, db.Eq("b", 2))
	}
	if err := p.Err(); err != nil {
		t.Fatalf("depth 64: %v", err)
	}
	if err := db.Or(p, db.Eq("c", 3)).Err(); !errors.Is(err, db.ErrInvalidPredicate) {
		t.Fatalf("depth 65 = %v", err)
	}
}

func TestBranchesAreIndependent(t *testing.T) { // DB-020
	rec := &recorder{query: func(string, []driver.Value) ([]string, [][]driver.Value, error) {
		return []string{"x"}, nil, nil
	}}

	h := newHarness(t, rec, func(c *db.Config) { c.MaxConnections, c.MaxIdleConnections = 4, 4 })
	base := db.Table("posts").Where(db.Eq("published", true))
	err := h.run(func(ctx context.Context) error {
		var wg sync.WaitGroup
		errs := make([]error, 40)
		for i := range errs {
			wg.Go(func() {
				var out []int64
				if i%2 == 0 {
					errs[i] = base.Where(db.GT("votes", i)).Get(ctx, &out)
				} else {
					errs[i] = base.OrderByDesc("created_at").Limit(i).Get(ctx, &out)
				}
			})
		}
		wg.Wait()
		var out []int64
		return errors.Join(append(errs, base.Get(ctx, &out))...)
	})
	if err != nil {
		t.Fatal(err)
	}
	stmts := rec.statements()
	if last := stmts[len(stmts)-1]; last != `SELECT * FROM "posts" WHERE "published" = $1` {
		t.Fatalf("base changed: %q", last)
	}
	for _, s := range stmts {
		if strings.Contains(s, "votes") && strings.Contains(s, "ORDER") {
			t.Fatalf("branches mixed: %q", s)
		}
	}
}

func TestErrorTextHasNoValues(t *testing.T) {
	rec := &recorder{exec: func(string, []driver.Value) (int64, error) { return 0, &sqlStateErr{"23505"} }}
	h := newHarness(t, rec, nil)
	err := h.run(func(ctx context.Context) error {
		return db.Table("users").Insert(ctx, db.Values{"email": "victim@example.com"})
	})
	if !errors.Is(err, db.ErrConflict) {
		t.Fatalf("err = %v", err)
	}
	var e *db.Error
	var drv *sqlStateErr
	if !errors.As(err, &e) || e.SQLState != "23505" || !errors.As(err, &drv) {
		t.Fatalf("structure lost: %#v", err)
	}
	if s := err.Error(); strings.Contains(s, "victim") || strings.Contains(s, "secret") {
		t.Fatalf("Error() leaks: %q", s)
	}
}

var _ = sql.ErrNoRows

package db_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"reflect"
	"strings"
	"testing"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
)

func TestToSQLNumbersRawFragmentsWithTheQuery(t *testing.T) {
	q := db.Table("posts").
		Select("id").
		SelectRaw(db.Raw("CASE WHEN votes > ? THEN 'hot?' ELSE ? END", 100, "cold"), "heat").
		Where(db.Eq("published", true)).
		WhereRaw(db.Raw("lower(title) LIKE ?", "a%")).
		Where(db.Or(db.Cond(db.Raw("data ?? 'tag'")), db.IsNull("hidden_at"))).
		OrderByRaw(db.Raw("CASE WHEN user_id = ? THEN 0 ELSE 1 END", 7)).
		OrderByRawDesc(db.Raw("coalesce(updated_at, created_at)")).
		Limit(5)
	sql, args, err := q.ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	want := `SELECT "id", (CASE WHEN votes > $1 THEN 'hot?' ELSE $2 END) AS "heat" FROM "posts"` +
		` WHERE "published" = $3 AND (lower(title) LIKE $4) AND ((data ? 'tag') OR "hidden_at" IS NULL)` +
		` ORDER BY (CASE WHEN user_id = $5 THEN 0 ELSE 1 END), (coalesce(updated_at, created_at)) DESC LIMIT $6`
	if sql != want {
		t.Fatalf("SQL  = %s\nwant = %s", sql, want)
	}
	if wantArgs := []any{100, "cold", true, "a%", 7, 5}; !reflect.DeepEqual(args, wantArgs) {
		t.Fatalf("args = %#v, want %#v", args, wantArgs)
	}
}

func TestToSQLMatchesWhatGetRuns(t *testing.T) {
	rec := &recorder{query: func(string, []driver.Value) ([]string, [][]driver.Value, error) {
		return []string{"id"}, nil, nil
	}}
	h := newHarness(t, rec, nil)
	q := db.Table("posts").Select("id").WhereRaw(db.Raw("votes BETWEEN ? AND ?", 1, 9)).OrderBy("id")
	sql, _, err := q.ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	if err := h.run(func(ctx context.Context) error { return q.Get(ctx, &ids) }); err != nil {
		t.Fatal(err)
	}
	if got := rec.statements(); len(got) != 1 || got[0] != sql {
		t.Fatalf("Get ran %q, ToSQL returned %q", got, sql)
	}
}

func TestRawAliasWorksInHaving(t *testing.T) {
	sql, args, err := db.Table("posts").
		Select("user_id").
		SelectRaw(db.Raw("SUM(CASE WHEN published THEN votes ELSE ? END)", 0), "score").
		GroupBy("user_id").
		Having(db.GT("score", 10)).
		ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	want := `SELECT "user_id", (SUM(CASE WHEN published THEN votes ELSE $1 END)) AS "score" FROM "posts"` +
		` GROUP BY "user_id" HAVING (SUM(CASE WHEN published THEN votes ELSE $2 END)) > $3`
	if sql != want || len(args) != 3 {
		t.Fatalf("SQL  = %s\nwant = %s\nargs = %v", sql, want, args)
	}
}

func TestModelToSQL(t *testing.T) {
	sql, args, err := model.Query[Post]().
		WhereRaw(db.Raw("votes % ? = 0", 2)).
		WhereHas("comments", db.Eq("body", "hi")).
		OrderByRaw(db.Raw("title IS NULL")).
		ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{`FROM "posts" WHERE (votes % $1 = 0) AND EXISTS (`, `"comments"."body" = $2`, `ORDER BY (title IS NULL)`} {
		if !strings.Contains(sql, part) {
			t.Fatalf("SQL %s lacks %s", sql, part)
		}
	}
	if !reflect.DeepEqual(args, []any{2, "hi"}) {
		t.Fatalf("args = %#v", args)
	}
	if _, _, err := model.Query[Post]().Where(db.Eq("nope", 1)).ToSQL(); !errors.Is(err, db.ErrUnknownColumn) {
		t.Fatalf("ToSQL of a bad column = %v, want ErrUnknownColumn", err)
	}
}

func TestRawRejectsWhatCouldEscapeItsPlace(t *testing.T) {
	for name, e := range map[string]db.Expr{
		"empty":           db.Raw("  "),
		"statement end":   db.Raw("1 = 1; DROP TABLE posts"),
		"line comment":    db.Raw("votes > ? -- x", 1),
		"block comment":   db.Raw("votes /* x */ > 1"),
		"dollar param":    db.Raw("votes > $1", 1),
		"dollar quote":    db.Raw("title = $$x$$"),
		"close paren":     db.Raw("1 = 1) OR (1 = 1"),
		"open paren":      db.Raw("(1 = 1"),
		"open quote":      db.Raw("title = 'x"),
		"backslash":       db.Raw(`title = E'\''`),
		"too few args":    db.Raw("votes > ?"),
		"too many args":   db.Raw("votes > ?", 1, 2),
		"predicate arg":   db.Raw("votes > ?", db.Eq("a", 1)),
		"digit after ?":   db.Raw("votes > ?0", 1),
		"invalid UTF-8":   db.Raw("title = '\xf4'"),
		"word before ?":   db.Raw("votes >a?", 1),
		"zero expression": {},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := db.Table("posts").WhereRaw(e).ToSQL()
			if !errors.Is(err, db.ErrInvalidQuery) {
				t.Fatalf("ToSQL = %v, want ErrInvalidQuery", err)
			}
		})
	}
	// Quoted text may hold what is refused outside quotes.
	if _, _, err := db.Table("posts").WhereRaw(db.Raw(`title <> ';--$(' AND "odd;name" IS NOT NULL`)).ToSQL(); err != nil {
		t.Fatalf("quoted text: %v", err)
	}
}

func TestRawOrderRefusedWhereItCannotWork(t *testing.T) {
	order := db.Raw("random()")
	if _, _, err := db.Table("posts").Select("id").Union(db.Table("drafts").Select("id")).OrderByRaw(order).ToSQL(); !errors.Is(err, db.ErrInvalidQuery) {
		t.Fatalf("union with raw order = %v", err)
	}
	if _, err := db.CursorPaginate[Post](t.Context(), db.Table("posts").OrderByRaw(order), db.Cursor("", 10)); !errors.Is(err, db.ErrUnsupported) {
		t.Fatalf("table cursor with raw order = %v", err)
	}
	if _, err := model.Query[Post]().OrderByRaw(order).CursorPaginate(t.Context(), db.Cursor("", 10)); !errors.Is(err, db.ErrUnsupported) {
		t.Fatalf("model cursor with raw order = %v", err)
	}
	if _, _, err := model.Query[User]().WithQuery("posts", model.Query[Post]().OrderByRaw(order)).ToSQL(); !errors.Is(err, db.ErrUnsupported) {
		t.Fatalf("eager load with raw order = %v", err)
	}
}

// TestCursorsOverScalarsFailWithoutPanic: a scalar destination has no
// fields to seek on, and used to dereference a nil model.
func TestCursorsOverScalarsFailWithoutPanic(t *testing.T) {
	rec := &recorder{}
	h := newHarness(t, rec, nil)
	err := h.run(func(ctx context.Context) error {
		for _, err := range db.LazyByID[int64](ctx, db.Table("posts").Select("id"), "id", 10) {
			if err != nil {
				return err
			}
		}
		return nil
	})
	if !errors.Is(err, db.ErrInvalidQuery) {
		t.Fatalf("LazyByID[int64] = %v, want ErrInvalidQuery", err)
	}
	err = h.run(func(ctx context.Context) error {
		_, err := db.CursorPaginate[int64](ctx, db.Table("posts").Select("id").OrderBy("id"), db.Cursor("", 10))
		return err
	})
	if !errors.Is(err, db.ErrInvalidQuery) {
		t.Fatalf("CursorPaginate[int64] = %v, want ErrInvalidQuery", err)
	}
}

func TestAggregatesNeedAnAlias(t *testing.T) {
	for name, q := range map[string]db.Builder{
		"SelectCount": db.Table("posts").SelectCount("id", ""),
		"SelectSum":   db.Table("posts").SelectSum("votes", ""),
		"SelectRaw":   db.Table("posts").SelectRaw(db.Raw("1"), ""),
	} {
		if _, _, err := q.ToSQL(); !errors.Is(err, db.ErrInvalidQuery) || !strings.Contains(err.Error(), "alias") {
			t.Errorf("%s without alias: %v", name, err)
		}
	}
}

func TestRawCopiesByteArguments(t *testing.T) {
	b := []byte("abc")
	e := db.Raw("data = ?", b)
	b[0] = 'X'
	_, args, err := db.Table("posts").WhereRaw(e).ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	if got := string(args[0].([]byte)); got != "abc" {
		t.Fatalf("arg = %q, want the bytes at Raw time", got)
	}
}

package db_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/internal/plan"
	"github.com/go-origo/origo/database/model"
)

// A2: after-commit work and events of another app never join a transaction.
func TestCrossAppDeferredWorkRejected(t *testing.T) {
	rec1, rec2 := &recorder{}, &recorder{}
	e1, e2 := newEventApp(t, rec1), newEventApp(t, rec2)
	var afterErr, dispatchErr error
	e2.body = func(ctx context.Context) error {
		afterErr = db.AfterCommit(ctx, func(post context.Context) error {
			_, err := db.Exec(post, "LEAK")
			return err
		})
		dispatchErr = postCreated.Dispatch(ctx, PostCreatedData{ID: 9})
		return nil
	}
	err := e1.run(func(ctx context.Context) error {
		return db.Transaction(ctx, func(txctx context.Context) error {
			_, err := e2.cmd.Call(txctx, core.NoInput{})
			return err
		})
	})
	if err != nil || !errors.Is(afterErr, db.ErrTransactionEnded) || !errors.Is(dispatchErr, db.ErrTransactionEnded) {
		t.Fatalf("err %v, AfterCommit %v, Dispatch %v", err, afterErr, dispatchErr)
	}
	for _, s := range append(rec1.statements(), rec2.statements()...) {
		if s == "LEAK" {
			t.Fatal("callback of another app ran on the transaction's app")
		}
	}
	for _, e := range []*eventApp{e1, e2} {
		if d, p, _ := e.seen(); len(d) != 0 || len(p) != 0 {
			t.Fatalf("delivered %v published %v", d, p)
		}
	}
}

type ctxKey struct{}

// A2: AfterCommit with a nil ctx fails instead of panicking, and callbacks
// keep the values of the context they were registered with.
func TestAfterCommitNilAndContextValues(t *testing.T) {
	//lint:ignore SA1012 the nil context is the case under test
	if err := db.AfterCommit(nil, func(context.Context) error { return nil }); !errors.Is(err, db.ErrInvalidQuery) { //nolint:staticcheck // SA1012: nil ctx under test
		t.Fatalf("nil ctx = %v", err)
	}
	e := newEventApp(t, &recorder{})
	var got any
	err := e.run(func(ctx context.Context) error {
		return db.Transaction(ctx, func(txctx context.Context) error {
			inner := context.WithValue(txctx, ctxKey{}, "trace-1")
			return db.AfterCommit(inner, func(post context.Context) error { got = post.Value(ctxKey{}); return nil })
		})
	})
	if err != nil || got != "trace-1" {
		t.Fatalf("err %v value %v", err, got)
	}
}

// A4: a context bound to a borrowed pool (NoTransaction migration) rejects
// deferred work and is invalid once the migration returns.
func TestBorrowedPoolContext(t *testing.T) {
	rec := &recorder{}
	e := newEventApp(t, rec)
	err := e.run(func(ctx context.Context) error {
		pool, err := plan.OpenPool(ctx, 1)
		if err != nil {
			return err
		}
		defer pool.Close()
		bctx, end, err := plan.BindDB(ctx, pool)
		if err != nil {
			return err
		}
		ran := false
		if err := db.AfterCommit(bctx, func(context.Context) error { ran = true; return nil }); !errors.Is(err, db.ErrUnsupported) || ran {
			return errors.Join(errors.New("AfterCommit"), err)
		}
		if err := postCreated.Dispatch(bctx, PostCreatedData{ID: 1}); !errors.Is(err, db.ErrUnsupported) {
			return errors.Join(errors.New("Dispatch"), err)
		}
		if _, err := db.Exec(bctx, "BEFORE"); err != nil {
			return err
		}
		end()
		if _, err := db.Exec(bctx, "AFTER"); !errors.Is(err, db.ErrTransactionEnded) {
			return errors.Join(errors.New("Exec after end"), err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if s := rec.statements(); len(s) != 1 || s[0] != "BEFORE" {
		t.Fatalf("statements = %q", s)
	}
	if d, _, _ := e.seen(); len(d) != 0 {
		t.Fatalf("delivered %v", d)
	}
}

type Category struct {
	ID         int64
	ParentID   *int64
	Name       string
	Children   []Category `model:"has_many,foreign_key=parent_id"`
	ChildCount int64      `model:"count=children"`
}

func categoryHarness(t *testing.T, rec *recorder) *harness {
	return newHarness(t, rec, func(c *db.Config) {
		c.Models = []db.Model{model.Of[User](), model.Of[Post](), model.Of[Comment](), model.Of[Category]()}
	})
}

// C1: an aggregate whose alias is its own column compiles instead of
// recursing forever.
func TestHavingAliasNamedAfterItsColumn(t *testing.T) {
	rec := &recorder{}
	h := newHarness(t, rec, nil)
	err := h.run(func(ctx context.Context) error {
		var out []struct{ X int64 }
		_ = db.Table("orders").Select("user_id").SelectSum("total", "total").
			GroupBy("user_id").Having(db.GT("total", 100)).Get(ctx, &out)
		_ = db.Table("t").SelectSum("a", "b").SelectCount("b", "a").
			GroupBy("c").Having(db.GT("a", 1)).Get(ctx, &out)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`SELECT "user_id", SUM("total") AS "total" FROM "orders" GROUP BY "user_id" HAVING SUM("total") > $1`,
		`SELECT SUM("a") AS "b", COUNT("b") AS "a" FROM "t" GROUP BY "c" HAVING COUNT("b") > $1`,
	}
	if got := rec.statements(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("SQL = %q", got)
	}
}

// A1: a correlated subquery over the parent's own table aliases the child,
// so the correlation compares child and parent.
func TestSelfRelationCorrelation(t *testing.T) {
	rec := &recorder{query: func(string, []driver.Value) ([]string, [][]driver.Value, error) {
		return []string{"id"}, nil, nil
	}}
	h := categoryHarness(t, rec)
	err := h.run(func(ctx context.Context) error {
		_, _ = model.Query[Category]().Has("children").Get(ctx)
		_, _ = model.Query[Category]().WhereHas("children", db.Eq("categories.name", "x")).Get(ctx)
		_, _ = model.Query[Category]().WithCount("children").Get(ctx)
		_, _ = model.Query[Category]().Has("children.children").Get(ctx)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cols := `SELECT "id", "parent_id", "name" `
	want := []string{
		cols + `FROM "categories" WHERE EXISTS (SELECT 1 FROM "categories" AS "origo_r1" WHERE "origo_r1"."parent_id" = "categories"."id")`,
		cols + `FROM "categories" WHERE EXISTS (SELECT 1 FROM "categories" AS "origo_r1" WHERE "origo_r1"."parent_id" = "categories"."id" AND "origo_r1"."name" = $1)`,
		`SELECT "id", "parent_id", "name", (SELECT COUNT(*) FROM "categories" AS "origo_r1" WHERE "origo_r1"."parent_id" = "categories"."id") AS "origo_count_children" FROM "categories"`,
		cols + `FROM "categories" WHERE EXISTS (SELECT 1 FROM "categories" AS "origo_r1" WHERE "origo_r1"."parent_id" = "categories"."id" AND EXISTS (SELECT 1 FROM "categories" WHERE "categories"."parent_id" = "origo_r1"."id"))`,
	}
	got := rec.statements()
	if len(got) != len(want) {
		t.Fatalf("SQL = %q", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("SQL %d = %s\nwant    %s", i, got[i], want[i])
		}
	}
}

// A3: a table subquery inside a model query is checked before any SQL.
func TestModelQueryChecksTableSubqueries(t *testing.T) {
	rec := &recorder{}
	h := newHarness(t, rec, nil)
	for name, sub := range map[string]db.Builder{
		"unqualified with join": db.Table("users").Join("roles", "roles.id", "users.id").Select("id"),
		"unknown qualifier":     db.Table("users").Select("id").Where(db.Eq("ghost.id", 1)),
		"union width":           db.Table("users").Select("id").Union(db.Table("admins").Select("id", "name")),
	} {
		err := h.run(func(ctx context.Context) error {
			_, err := model.Query[Post]().Where(db.InQuery("user_id", sub)).Get(ctx)
			if err == nil {
				_, err = model.Query[User]().WhereHas("posts", db.InQuery("user_id", sub)).Count(ctx)
			}
			return err
		})
		if !errors.Is(err, db.ErrInvalidQuery) && !errors.Is(err, db.ErrUnknownColumn) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	err := h.run(func(ctx context.Context) error {
		sub := db.Table("users").Select("id").Where(db.Eq("ghost.id", 1))
		_, err := model.Query[User]().WhereHas("posts", db.InQuery("user_id", sub)).Count(ctx)
		return err
	})
	if !errors.Is(err, db.ErrUnknownColumn) {
		t.Errorf("where has: err = %v", err)
	}
	if s := rec.statements(); len(s) != 0 {
		t.Fatalf("statements = %q", s)
	}
}

// M5: the ranked outer query orders by output names, not by the child table.
func TestWithQueryLimitQualifiedOrder(t *testing.T) {
	rec := &recorder{query: func(q string, _ []driver.Value) ([]string, [][]driver.Value, error) {
		if strings.Contains(q, `FROM "users"`) && !strings.Contains(q, "origo_ranked") {
			return []string{"id", "name"}, [][]driver.Value{{int64(1), "a"}}, nil
		}
		return postCols, nil, nil
	}}
	h := newHarness(t, rec, nil)
	err := h.run(func(ctx context.Context) error {
		_, err := model.Query[User]().WithQuery("posts", model.Query[Post]().OrderByDesc("posts.created_at").Limit(2)).Get(ctx)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	got := rec.statements()
	if len(got) != 2 {
		t.Fatalf("SQL = %q", got)
	}
	if !strings.Contains(got[1], `ORDER BY "posts"."created_at" DESC, "posts"."id") AS "origo_rn"`) ||
		!strings.HasSuffix(got[1], `AS "origo_ranked" WHERE "origo_rn" <= $2 ORDER BY "created_at" DESC, "id"`) {
		t.Fatalf("SQL = %s", got[1])
	}
}

// M1: LoadMissing checks every path and loads nested levels below loaded
// ones; LoadMany leaves records unchanged on error.
func TestLoadMissingNestedAndLoadManyAtomic(t *testing.T) {
	failComments := false
	rec := &recorder{query: func(q string, _ []driver.Value) ([]string, [][]driver.Value, error) {
		switch {
		case strings.Contains(q, `FROM "comments"`):
			if failComments {
				return nil, nil, &sqlStateErr{"XX000"}
			}
			return []string{"id", "post_id", "user_id", "body"}, [][]driver.Value{{int64(5), int64(1), int64(1), "hi"}}, nil
		case strings.Contains(q, `FROM "posts"`):
			return postCols, [][]driver.Value{postRow(1, "a")}, nil
		}
		return []string{"id"}, nil, nil
	}}
	h := newHarness(t, rec, nil)
	err := h.run(func(ctx context.Context) error {
		u := User{ID: 1, Posts: []Post{{ID: 1, UserID: 1}}}
		if err := model.LoadMissing(ctx, &u, "posts.autor"); !errors.Is(err, db.ErrUnknownRelation) {
			return errors.Join(errors.New("unknown path"), err)
		}
		if err := model.LoadMissing(ctx, &u, "posts.comments"); err != nil {
			return err
		}
		if len(u.Posts) != 1 || len(u.Posts[0].Comments) != 1 || u.Posts[0].Comments[0].Body != "hi" {
			return errors.New("nested comments not loaded")
		}
		users := []User{{ID: 1}}
		failComments = true
		if err := model.LoadMany(ctx, users, "posts.comments"); err == nil {
			return errors.New("LoadMany succeeded")
		}
		if users[0].Posts != nil {
			return errors.New("LoadMany changed records on error")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if s := rec.statements(); len(s) != 3 || !strings.Contains(s[0], `FROM "comments"`) {
		t.Fatalf("statements = %q", s)
	}
}

type Memo struct {
	ID        int64
	Slug      string
	Body      string
	UpdatedAt time.Time
}

var memoStamp = time.Date(2020, 2, 2, 0, 0, 0, 0, time.UTC)

func (n *Memo) BeforeCreate(ctx context.Context) error {
	_, err := db.Exec(ctx, "HOOK")
	return err
}

func (n *Memo) BeforeUpdate(context.Context) error {
	n.UpdatedAt = memoStamp
	return nil
}

func (n *Memo) BeforeDelete(context.Context) error {
	n.Body = "mutated"
	return nil
}

var memoCols = []string{"id", "slug", "body", "updated_at"}

// M3: writes leave *m unchanged when the commit fails, honor an UpdatedAt
// set by BeforeUpdate, roll back BeforeCreate of a FirstOrCreate that lost
// the race, and keep *m intact when a force delete fails.
func TestWriteHooksAndRollback(t *testing.T) {
	var failCommit bool
	var selects int
	var stamp any
	rec := &recorder{
		query: func(q string, args []driver.Value) ([]string, [][]driver.Value, error) {
			switch {
			case strings.HasPrefix(q, "UPDATE"):
				stamp = args[1]
				return memoCols, [][]driver.Value{{int64(1), "s", "x", args[1]}}, nil
			case strings.HasPrefix(q, "INSERT"):
				return memoCols, nil, nil // ON CONFLICT DO NOTHING skipped the row
			case strings.HasPrefix(q, "SELECT"):
				selects++
				if selects == 1 {
					return memoCols, nil, nil
				}
				return memoCols, [][]driver.Value{{int64(9), "s", "winner", memoStamp}}, nil
			}
			return []string{"x"}, nil, nil
		},
		exec: func(q string, _ []driver.Value) (int64, error) {
			switch {
			case q == "COMMIT" && failCommit:
				return 0, &sqlStateErr{"40001"}
			case strings.HasPrefix(q, "DELETE"):
				return 0, nil
			}
			return 1, nil
		},
	}
	h := newHarness(t, rec, func(c *db.Config) { c.Models = []db.Model{model.Of[Memo]()} })
	err := h.run(func(ctx context.Context) error {
		n := Memo{ID: 1, Slug: "s", Body: "old"}
		failCommit = true
		if err := model.Update(ctx, &n, db.Values{"body": "x"}); err == nil {
			return errors.New("update with failed commit succeeded")
		}
		if n.Body != "old" || !n.UpdatedAt.IsZero() {
			return errors.New("update changed *m before the commit")
		}
		failCommit = false
		if err := model.Update(ctx, &n, db.Values{"body": "x"}); err != nil {
			return err
		}
		if stamp != memoStamp {
			return errors.New("UpdatedAt from BeforeUpdate not written")
		}
		got, created, err := model.FirstOrCreate[Memo](ctx, db.Values{"slug": "s"}, nil)
		if err != nil || created || got.Body != "winner" {
			return errors.Join(errors.New("first or create"), err)
		}
		d := Memo{ID: 5, Body: "keep"}
		if err := model.ForceDelete(ctx, &d); !errors.Is(err, db.ErrNotFound) || d.Body != "keep" {
			return errors.Join(errors.New("force delete"), err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s := rec.statements()
	var tail []string
	for i, q := range s {
		if strings.HasPrefix(q, "SELECT") {
			tail = s[i:]
			break
		}
	}
	if len(tail) < 6 || tail[1] != "BEGIN" || tail[2] != "HOOK" || !strings.HasPrefix(tail[3], "INSERT") || tail[4] != "ROLLBACK" || !strings.HasPrefix(tail[5], "SELECT") {
		t.Fatalf("first or create statements = %q", tail)
	}
}

// M6: Configure can replace a DATABASE_URL the environment left empty.
func TestConfigureOverridesEmptyEnvURL(t *testing.T) {
	rec := &recorder{}
	app, err := newApp(map[string]string{"DATABASE_URL": ""}, func(c *db.Config) {
		c.URL = "fake://h/d"
		c.Drivers = []db.Driver{fakeDriver(rec)}
	})
	if err != nil {
		t.Fatalf("New = %v", err)
	}
	_ = app.Close(context.Background())
}

// M8: LazyByID refuses unions and a projection without the key; cursor
// pagination needs the order columns selected and cursor-encodable types,
// checked before any SQL.
func TestKeysetIteratorsChecks(t *testing.T) {
	rec := &recorder{}
	h := newHarness(t, rec, nil)
	type row struct {
		ID    int64
		Title string
		Score float64
	}
	err := h.run(func(ctx context.Context) error {
		union := db.Table("posts").Select("id", "title").Union(db.Table("drafts").Select("id", "title"))
		for _, err := range db.LazyByID[row](ctx, union, "id", 10) {
			if !errors.Is(err, db.ErrUnsupported) {
				return errors.Join(errors.New("union"), err)
			}
		}
		for _, err := range db.LazyByID[row](ctx, db.Table("posts").Select("title"), "id", 10) {
			if !errors.Is(err, db.ErrInvalidQuery) {
				return errors.Join(errors.New("lazy projection"), err)
			}
		}
		if _, err := db.CursorPaginate[row](ctx, db.Table("posts").Select("title").OrderBy("id"), db.Cursor("", 10)); !errors.Is(err, db.ErrInvalidQuery) {
			return errors.Join(errors.New("cursor projection"), err)
		}
		if _, err := db.CursorPaginate[row](ctx, db.Table("posts").OrderBy("score"), db.Cursor("", 10)); !errors.Is(err, db.ErrUnsupported) {
			return errors.Join(errors.New("cursor type"), err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if s := rec.statements(); len(s) != 0 {
		t.Fatalf("statements = %q", s)
	}
}

type NullPK struct {
	ID   *int64
	Name string
}

type SelfSameKey struct {
	ID       int64
	ParentID int64
	Kids     []SelfSameKey `model:"has_many,foreign_key=id"`
}

type Tag struct {
	ID   int64
	Name string
}

type SamePivot struct {
	ID   int64
	Tags []Tag `model:"belongs_to_many,foreign_pivot_key=k_id,related_pivot_key=k_id"`
}

type Account struct {
	ID   int64
	Code *int64
}

type Member struct {
	ID          int64
	AccountCode *int64
	Account     *Account `model:"belongs_to,foreign_key=account_code,owner_key=code"`
}

// B3: invalid keys fail at describe time; Associate takes a nullable owner key.
func TestModelKeyEdgeCases(t *testing.T) {
	rec := &recorder{}
	h := newHarness(t, rec, nil)
	err := h.run(func(ctx context.Context) error {
		if _, err := model.Query[NullPK]().Get(ctx); err == nil || !strings.Contains(err.Error(), "nullable") {
			return errors.Join(errors.New("nullable pk"), err)
		}
		if _, err := model.Query[SelfSameKey]().Has("kids").Get(ctx); err == nil || !strings.Contains(err.Error(), "other than its local key") {
			return errors.Join(errors.New("self same key"), err)
		}
		if _, err := model.Query[SamePivot]().Has("tags").Get(ctx); err == nil || !strings.Contains(err.Error(), "distinct") {
			return errors.Join(errors.New("same pivot keys"), err)
		}
		code := int64(42)
		m := Member{ID: 1}
		if err := model.Associate(&m, "account", &Account{ID: 2, Code: &code}); err != nil {
			return err
		}
		if m.AccountCode == nil || *m.AccountCode != 42 || m.Account == nil {
			return errors.New("Associate did not set the key")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if s := rec.statements(); len(s) != 0 {
		t.Fatalf("statements = %q", s)
	}
}

// B1: LastPage tolerates a size below 1.
func TestLastPageZeroSize(t *testing.T) {
	if n := db.LastPage(10, 0); n != 1 {
		t.Fatalf("LastPage(10, 0) = %d", n)
	}
	if n := db.LastPage(10, 3); n != 4 {
		t.Fatalf("LastPage(10, 3) = %d", n)
	}
}

// M4: a driver error while iterating rows is sanitized and classified, so a
// serialization failure there retries the transaction.
func TestRowsErrorClassified(t *testing.T) {
	fails := 1
	rec := &recorder{
		query: func(string, []driver.Value) ([]string, [][]driver.Value, error) {
			return []string{"count"}, nil, nil
		},
		nextErr: func(string) error {
			if fails > 0 {
				fails--
				return &sqlStateErr{"40001"}
			}
			return nil
		},
	}
	h := newHarness(t, rec, nil)
	var raw error
	err := h.run(func(ctx context.Context) error {
		_, raw = db.Table("posts").Count(ctx)
		fails = 1
		return db.Transaction(ctx, func(ctx context.Context) error {
			_, err := db.Table("posts").Count(ctx)
			if errors.Is(err, db.ErrInvalidQuery) {
				return nil // the retry reached the empty fake result
			}
			return err
		}, db.Attempts(2))
	})
	if err != nil {
		t.Fatal(err)
	}
	var e *db.Error
	if !errors.As(raw, &e) || e.SQLState != "40001" || strings.Contains(raw.Error(), "secret") {
		t.Fatalf("raw rows error = %v", raw)
	}
	want := []string{"SELECT COUNT(*) FROM \"posts\"", "BEGIN", "SELECT COUNT(*) FROM \"posts\"", "ROLLBACK", "BEGIN", "SELECT COUNT(*) FROM \"posts\"", "COMMIT"}
	if got := rec.statements(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("statements = %q", got)
	}
}

// B2: Count and Exists report a bad eager path; a union branch cannot skip
// locked rows silently.
func TestCountExistsEagerErrorsAndUnionSkipLocked(t *testing.T) {
	rec := &recorder{}
	h := newHarness(t, rec, nil)
	err := h.run(func(ctx context.Context) error {
		if _, err := model.Query[Post]().With("bad").Count(ctx); !errors.Is(err, db.ErrUnknownRelation) {
			return errors.Join(errors.New("count"), err)
		}
		if _, err := model.Query[Post]().With("bad").Exists(ctx); !errors.Is(err, db.ErrUnknownRelation) {
			return errors.Join(errors.New("exists"), err)
		}
		var ids []int64
		err := db.Table("a").Select("id").Union(db.Table("b").Select("id").SkipLocked()).Get(ctx, &ids)
		if !errors.Is(err, db.ErrInvalidQuery) {
			return errors.Join(errors.New("union"), err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if s := rec.statements(); len(s) != 0 {
		t.Fatalf("statements = %q", s)
	}
}

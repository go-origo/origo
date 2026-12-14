package db_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/internal/plan"
	"github.com/go-origo/origo/database/model"
)

// R1: a WithQuery filter with an invalid table subquery fails before any
// SQL, with no parents and in Count and Exists.
func TestWithQueryChecksSubqueriesFirst(t *testing.T) {
	rec := &recorder{}
	h := newHarness(t, rec, nil)
	bad := db.Table("users").Join("roles", "roles.id", "users.id").Select("id")
	posts := model.Query[Post]().Where(db.InQuery("user_id", bad))
	err := h.run(func(ctx context.Context) error {
		q := model.Query[User]().WithQuery("posts", posts)
		if _, err := q.Get(ctx); !errors.Is(err, db.ErrInvalidQuery) {
			return errors.Join(errors.New("get"), err)
		}
		if _, err := q.Count(ctx); !errors.Is(err, db.ErrInvalidQuery) {
			return errors.Join(errors.New("count"), err)
		}
		if _, err := q.Exists(ctx); !errors.Is(err, db.ErrInvalidQuery) {
			return errors.Join(errors.New("exists"), err)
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

type Ticket struct {
	ID   int64
	Code string
}

var ticketHookErr error

func (k *Ticket) BeforeCreate(context.Context) error {
	if ticketHookErr != nil && k.Code == "before" {
		return ticketHookErr
	}
	return nil
}

func (k *Ticket) AfterCreate(context.Context) error {
	if ticketHookErr != nil && k.Code == "after" {
		return ticketHookErr
	}
	return nil
}

// R2: a db.ErrNotFound from a create hook of FirstOrCreate is returned as
// is, rolled back, and not taken for a lost race (no second read).
func TestFirstOrCreateHookNotFound(t *testing.T) {
	rec := &recorder{query: func(q string, args []driver.Value) ([]string, [][]driver.Value, error) {
		if strings.HasPrefix(q, "INSERT") {
			return []string{"id", "code"}, [][]driver.Value{{int64(1), args[0]}}, nil
		}
		return []string{"id", "code"}, nil, nil
	}}
	h := newHarness(t, rec, func(c *db.Config) { c.Models = []db.Model{model.Of[Ticket]()} })
	hookErr := &db.Error{Kind: db.ErrNotFound, Model: "Tenant"}
	ticketHookErr = hookErr
	t.Cleanup(func() { ticketHookErr = nil })
	for _, code := range []string{"before", "after"} {
		n := len(rec.statements())
		err := h.run(func(ctx context.Context) error {
			_, created, err := model.FirstOrCreate[Ticket](ctx, db.Values{"code": code}, nil)
			if created {
				return errors.New("created")
			}
			return err
		})
		if e, ok := errors.AsType[*db.Error](err); !ok || e != hookErr {
			t.Fatalf("%s: err = %v", code, err)
		}
		s := rec.statements()[n:]
		if s[len(s)-1] != "ROLLBACK" || strings.Count(strings.Join(s, "\n"), "SELECT") != 1 {
			t.Fatalf("%s: statements = %q", code, s)
		}
	}
}

// R3: AfterCommitError gets a live context bounded by the after-commit
// deadline.
func TestAfterCommitErrorContextLive(t *testing.T) {
	var live error
	var hasDeadline bool
	h := newHarness(t, &recorder{}, func(c *db.Config) {
		c.AfterCommitError = func(ctx context.Context, _ error) {
			live = ctx.Err()
			_, hasDeadline = ctx.Deadline()
		}
	})
	err := h.run(func(ctx context.Context) error {
		return db.Transaction(ctx, func(txctx context.Context) error {
			return db.AfterCommit(txctx, func(context.Context) error { return errors.New("boom") })
		})
	})
	if err != nil || live != nil || !hasDeadline {
		t.Fatalf("err %v, ctx.Err %v, deadline %v", err, live, hasDeadline)
	}
}

// R4: a command of another app called with a borrowed pool's context gets
// the cross-app error, not the migration one.
func TestBorrowedPoolCrossApp(t *testing.T) {
	e1, e2 := newEventApp(t, &recorder{}), newEventApp(t, &recorder{})
	var afterErr, dispatchErr error
	e2.body = func(ctx context.Context) error {
		afterErr = db.AfterCommit(ctx, func(context.Context) error { return nil })
		dispatchErr = postCreated.Dispatch(ctx, PostCreatedData{ID: 1})
		return nil
	}
	err := e1.run(func(ctx context.Context) error {
		pool, err := plan.OpenPool(ctx, 1)
		if err != nil {
			return err
		}
		defer pool.Close()
		bctx, end, err := plan.BindDB(ctx, pool)
		if err != nil {
			return err
		}
		defer end()
		_, err = e2.cmd.Call(bctx, core.NoInput{})
		return err
	})
	if err != nil || !errors.Is(afterErr, db.ErrTransactionEnded) || !errors.Is(dispatchErr, db.ErrTransactionEnded) {
		t.Fatalf("err %v, AfterCommit %v, Dispatch %v", err, afterErr, dispatchErr)
	}
}

// R4: a table subquery inside WhereHas on a self relation sees the aliased
// child by its table name, unless it reads that table itself.
func TestSelfRelationNestedSubquery(t *testing.T) {
	rec := &recorder{query: func(string, []driver.Value) ([]string, [][]driver.Value, error) {
		return []string{"id", "parent_id", "name"}, nil, nil
	}}
	h := categoryHarness(t, rec)
	err := h.run(func(ctx context.Context) error {
		tags := db.Table("tags").Where(db.Eq("tags.cat_id", db.Col("categories.id")))
		if _, err := model.Query[Category]().WhereHas("children", db.ExistsQuery(tags)).Get(ctx); err != nil {
			return err
		}
		own := db.Table("categories").Select("id").Where(db.Eq("categories.name", "y"))
		if _, err := model.Query[Category]().WhereHas("children", db.InQuery("id", own)).Get(ctx); err != nil {
			return err
		}
		tags = tags.Select("cat_id")
		for _, sub := range []db.Builder{tags.Union(own), own.UnionAll(tags)} {
			if _, err := model.Query[Category]().WhereHas("children", db.ExistsQuery(sub)).Get(ctx); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got := rec.statements()
	want := []string{
		`FROM "tags" WHERE "tags"."cat_id" = "origo_r1"."id"`,
		`FROM "categories" WHERE "categories"."name" = $1`,
		`FROM "tags" WHERE "tags"."cat_id" = "origo_r1"."id" UNION SELECT "id" FROM "categories" WHERE "categories"."name" = $1`,
		`FROM "categories" WHERE "categories"."name" = $1 UNION ALL SELECT "cat_id" FROM "tags" WHERE "tags"."cat_id" = "origo_r1"."id"`,
	}
	if len(got) != len(want) {
		t.Fatalf("SQL = %q", got)
	}
	for i := range want {
		if !strings.Contains(got[i], want[i]) {
			t.Errorf("SQL %d = %s\nwant part %s", i, got[i], want[i])
		}
	}
}

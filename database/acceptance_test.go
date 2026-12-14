package db_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
)

// Note is a soft-deletable model.
type Note struct {
	ID        int64
	Title     string
	DeletedAt model.DeletedAt
}

func noSQL(t *testing.T, rec *recorder) {
	t.Helper()
	if got := rec.statements(); len(got) != 0 {
		t.Fatalf("statements = %q", got)
	}
}

func TestPatchWritesPresentFields(t *testing.T) { // DB-027, DB-028
	type patch struct {
		Title     core.Sometimes[string] `db:"title"`
		Published core.Sometimes[bool]   `db:"published"`
	}
	rec := postsRecorder(postRow(7, "kept"))
	h := newHarness(t, rec, nil)
	p := Post{ID: 7, Title: "kept", Published: true}
	if err := h.run(func(ctx context.Context) error { return model.Patch(ctx, &p, patch{}) }); err != nil {
		t.Fatal(err)
	}
	noSQL(t, rec)
	err := h.run(func(ctx context.Context) error {
		return model.Patch(ctx, &p, patch{Published: core.Some(false)})
	})
	if err != nil {
		t.Fatal(err)
	}
	got := rec.statements()
	if len(got) != 1 || !strings.HasPrefix(got[0], `UPDATE "posts" SET "published" = $1, "updated_at" = $2 WHERE "id" = $3 RETURNING `) {
		t.Fatalf("SQL = %q", got)
	}
	if args := rec.lastArgs(); args[0] != false || args[2] != int64(7) {
		t.Fatalf("args = %#v", args)
	}
}

func TestImplicitSoftDeleteFilterIsNotAWhere(t *testing.T) { // DB-029
	rec := &recorder{}
	h := newHarness(t, rec, nil)
	err := h.run(func(ctx context.Context) error {
		_, err := model.Query[Note]().Update(ctx, db.Values{"title": "x"})
		return err
	})
	if !errors.Is(err, db.ErrMissingWhere) {
		t.Fatalf("err = %v", err)
	}
	noSQL(t, rec)
	err = h.run(func(ctx context.Context) error {
		_, err := model.Query[Note]().Where(db.Eq("id", 1)).Delete(ctx)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `UPDATE "notes" SET "deleted_at" = $1 WHERE "id" = $2 AND "deleted_at" IS NULL`
	if got := rec.statements(); len(got) != 1 || got[0] != want {
		t.Fatalf("SQL = %q\nwant  %q", got, want)
	}
}

// graphRecorder answers posts, users and comments queries by table.
func graphRecorder(posts int) *recorder {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return &recorder{query: func(q string, args []driver.Value) ([]string, [][]driver.Value, error) {
		switch {
		case strings.Contains(q, `FROM "posts"`):
			var rows [][]driver.Value
			for i := range posts {
				rows = append(rows, []driver.Value{int64(i + 1), int64(i%10 + 1), fmt.Sprint("p", i), true, int64(0), t0, t0})
			}
			return postCols, rows, nil
		case strings.Contains(q, `FROM "users"`):
			var rows [][]driver.Value
			for _, a := range args {
				rows = append(rows, []driver.Value{a, fmt.Sprint("u", a)})
			}
			return []string{"id", "name"}, rows, nil
		case strings.Contains(q, `FROM "comments"`):
			var rows [][]driver.Value
			for i, a := range args {
				rows = append(rows, []driver.Value{int64(i + 1), a, int64(i%5 + 1), "c"})
			}
			return []string{"id", "post_id", "user_id", "body"}, rows, nil
		}
		return nil, nil, fmt.Errorf("unexpected %s", q)
	}}
}

func TestEagerLoadWithoutNPlusOne(t *testing.T) { // DB-030
	rec := graphRecorder(100)
	h := newHarness(t, rec, nil)
	var posts []Post
	err := h.run(func(ctx context.Context) (err error) {
		posts, err = model.Query[Post]().With("user", "comments.user").Get(ctx)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := rec.statements(); len(got) != 4 {
		t.Fatalf("%d statements: %q", len(got), got)
	}
	for _, p := range posts {
		if p.User == nil || p.User.ID != p.UserID || len(p.Comments) != 1 || p.Comments[0].User == nil {
			t.Fatalf("post %d not populated: %+v", p.ID, p)
		}
	}
	users := rec.statements()[1]
	if !strings.Contains(users, `"id" IN (`) {
		t.Fatalf("users SQL = %q", users)
	}
	// Ten distinct user keys, deduplicated.
	if n := strings.Count(users, "$"); n != 10 {
		t.Fatalf("users SQL binds %d keys: %q", n, users)
	}
}

func TestUnknownNestedRelationBeforeSQL(t *testing.T) { // DB-031
	rec := graphRecorder(1)
	h := newHarness(t, rec, nil)
	err := h.run(func(ctx context.Context) error {
		_, err := model.Query[Post]().With("comments.autor").Get(ctx)
		return err
	})
	if !errors.Is(err, db.ErrUnknownRelation) || !strings.Contains(err.Error(), "comments.autor") {
		t.Fatalf("err = %v", err)
	}
	noSQL(t, rec)
}

func TestNoParentsNoChildQueries(t *testing.T) { // DB-032
	rec := graphRecorder(0)
	h := newHarness(t, rec, nil)
	if err := h.run(func(ctx context.Context) error {
		_, err := model.Query[Post]().With("user", "comments").Get(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := rec.statements(); len(got) != 1 {
		t.Fatalf("statements = %q", got)
	}
}

func TestConstrainedEagerLimitPerParent(t *testing.T) { // DB-033
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rec := &recorder{query: func(q string, args []driver.Value) ([]string, [][]driver.Value, error) {
		if strings.Contains(q, `FROM "users"`) && !strings.Contains(q, "IN") {
			return []string{"id", "name"}, [][]driver.Value{{int64(1), "a"}, {int64(2), "b"}, {int64(3), "c"}}, nil
		}
		var rows [][]driver.Value
		for u := int64(1); u <= 3; u++ {
			for i := range int64(2) {
				rows = append(rows, []driver.Value{u*10 + i, u, "t", true, 10 - i, t0, t0})
			}
		}
		return postCols, rows, nil
	}}
	h := newHarness(t, rec, nil)
	var users []User
	err := h.run(func(ctx context.Context) (err error) {
		users, err = model.Query[User]().
			WithQuery("posts", model.Query[Post]().OrderByDesc("votes").Limit(2)).Get(ctx)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	got := rec.statements()
	if len(got) != 2 || !strings.Contains(got[1], "ROW_NUMBER() OVER (PARTITION BY") || !strings.Contains(got[1], `"origo_rn" <= $`) {
		t.Fatalf("statements = %q", got)
	}
	for _, u := range users {
		if len(u.Posts) != 2 || u.Posts[0].Votes < u.Posts[1].Votes {
			t.Fatalf("user %d posts = %+v", u.ID, u.Posts)
		}
	}
}

func TestSimplePaginateReadsOneExtraRow(t *testing.T) { // DB-034
	rec := postsRecorder(postRow(1, "a"), postRow(2, "b"), postRow(3, "c"))
	h := newHarness(t, rec, nil)
	var page db.SimplePaginator[Post]
	err := h.run(func(ctx context.Context) (err error) {
		page, err = model.Query[Post]().OrderBy("id").SimplePaginate(ctx, db.Page(1, 2))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Data) != 2 || !page.HasMore {
		t.Fatalf("page = %+v", page)
	}
	got := rec.statements()
	if len(got) != 1 || !strings.HasSuffix(got[0], `ORDER BY "id", "id" LIMIT $1 OFFSET $2`) && !strings.HasSuffix(got[0], `ORDER BY "id" LIMIT $1 OFFSET $2`) {
		t.Fatalf("SQL = %q", got)
	}
	if args := rec.lastArgs(); args[0] != int64(3) {
		t.Fatalf("limit = %v", args)
	}
}

func TestCursorOrderMismatch(t *testing.T) { // DB-035
	rec := postsRecorder(postRow(1, "a"), postRow(2, "b"))
	h := newHarness(t, rec, nil)
	var token string
	if err := h.run(func(ctx context.Context) error {
		p, err := model.Query[Post]().OrderBy("title").CursorPaginate(ctx, db.Cursor("", 1))
		token = p.NextCursor
		return err
	}); err != nil || token == "" {
		t.Fatal(token, err)
	}
	before := len(rec.statements())
	err := h.run(func(ctx context.Context) error {
		_, err := model.Query[Post]().OrderByDesc("title").CursorPaginate(ctx, db.Cursor(token, 1))
		return err
	})
	if err == nil {
		t.Fatal("cursor accepted with another order")
	}
	if n := len(rec.statements()); n != before {
		t.Fatalf("%d statements ran", n-before)
	}
}

func TestCursorEarlyBreakReleasesConnection(t *testing.T) { // DB-036
	rec := &recorder{query: func(q string, _ []driver.Value) ([]string, [][]driver.Value, error) {
		if strings.Contains(q, "count(") || strings.Contains(q, "COUNT(") {
			return []string{"count"}, [][]driver.Value{{int64(3)}}, nil
		}
		return postCols, [][]driver.Value{postRow(1, "a"), postRow(2, "b"), postRow(3, "c")}, nil
	}}
	h := newHarness(t, rec, nil)
	err := h.run(func(ctx context.Context) error {
		for _, err := range model.Query[Post]().Cursor(ctx) {
			if err != nil {
				return err
			}
			break
		}
		// MaxConnections is 1: a leaked connection would block here.
		_, err := model.Query[Post]().Count(ctx)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := rec.statements(); len(got) != 2 {
		t.Fatalf("statements = %q", got)
	}
	rec.mu.Lock()
	open := rec.openRows
	rec.mu.Unlock()
	if open != 0 {
		t.Fatalf("%d result sets open", open)
	}
}

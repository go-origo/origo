package db_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"testing"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/internal/plan"
	"github.com/go-origo/origo/database/model"
)

type Clip struct {
	ID        int64
	Title     string
	Votes     int64
	DeletedAt model.DeletedAt
}

// Every write of records tells plan.Written once, after it succeeded; bulk and
// failed ones do not.
func TestWrittenHook(t *testing.T) {
	var got []string
	plan.Written = func(ctx context.Context, d *plan.Desc, keys []any, columns []string) {
		slices.Sort(columns)
		got = append(got, fmt.Sprint(d.Table, " ", keys, " ", columns))
		if err := db.AfterCommit(ctx, func(context.Context) error { got = append(got, "committed"); return nil }); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { plan.Written = nil })
	rec := &recorder{query: func(string, []driver.Value) ([]string, [][]driver.Value, error) {
		return []string{"id", "title", "votes", "deleted_at"}, [][]driver.Value{{int64(7), "a", int64(1), nil}}, nil
	}}
	h := newHarness(t, rec, nil)
	errRollback := errors.New("roll back")
	clip := Clip{ID: 7}
	for _, test := range []struct {
		name string
		run  func(ctx context.Context) error
		want []string
	}{
		{"Create", func(ctx context.Context) error { return model.Create(ctx, &Clip{}) }, []string{"clips [7] []", "committed"}},
		{"CreateMany", func(ctx context.Context) error { return model.CreateMany(ctx, []Clip{{}, {}}) }, []string{"clips [7 7] []", "committed"}},
		{"Update", func(ctx context.Context) error { return model.Update(ctx, &clip, db.Values{"title": "b"}) }, []string{"clips [7] [title]", "committed"}},
		{"Save", func(ctx context.Context) error { return model.Save(ctx, &clip) }, []string{"clips [7] [title votes]", "committed"}},
		{"Increment", func(ctx context.Context) error { return model.Increment(ctx, &clip, "votes", 1) }, []string{"clips [7] [votes]", "committed"}},
		{"Upsert", func(ctx context.Context) error {
			return model.Upsert(ctx, &clip, db.Conflict("title"), db.UpdateColumns("votes"))
		}, []string{"clips [7] []", "committed"}},
		{"Delete", func(ctx context.Context) error { return model.Delete(ctx, &clip) }, []string{"clips [7] []", "committed"}},
		{"ForceDelete", func(ctx context.Context) error { return model.ForceDelete(ctx, &clip) }, []string{"clips [7] []", "committed"}},
		{"Restore", func(ctx context.Context) error { return model.Restore(ctx, &clip) }, []string{"clips [7] []", "committed"}},
		{"transaction", func(ctx context.Context) error {
			return db.Transaction(ctx, func(ctx context.Context) error { return model.Create(ctx, &Clip{}) })
		}, []string{"clips [7] []", "committed"}},
		{"rollback", func(ctx context.Context) error {
			err := db.Transaction(ctx, func(ctx context.Context) error {
				if err := model.Create(ctx, &Clip{}); err != nil {
					return err
				}
				return errRollback
			})
			if !errors.Is(err, errRollback) {
				return err
			}
			return nil
		}, []string{"clips [7] []"}},
		{"bulk", func(ctx context.Context) error {
			_, err := model.Query[Clip]().Where(db.Eq("id", 7)).Update(ctx, db.Values{"title": "c"})
			return err
		}, nil},
		{"found", func(ctx context.Context) error {
			_, _, err := model.FirstOrCreate[Clip](ctx, db.Values{"title": "a"}, nil)
			return err
		}, nil},
	} {
		got = nil
		if err := h.run(test.run); err != nil {
			t.Errorf("%s: %v", test.name, err)
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("%s: got %q, want %q", test.name, got, test.want)
		}
	}
	rec.query = func(string, []driver.Value) ([]string, [][]driver.Value, error) {
		return nil, nil, &sqlStateErr{"23505"}
	}
	got = nil
	if err := h.run(func(ctx context.Context) error { return model.Create(ctx, &Clip{}) }); err == nil || got != nil {
		t.Errorf("a failed write: %v, %q", err, got)
	}
}

func TestPredicateComparisons(t *testing.T) {
	c, ok := db.And(db.Eq("a", 1), db.And(db.In("b", 1, 2), db.IsNull("c")), db.Between("d", 3, 4)).Comparisons()
	want := []plan.Comparison{
		{Op: plan.OpEq, Column: "a", Args: []any{1}},
		{Op: plan.OpIn, Column: "b", Args: []any{1, 2}},
		{Op: plan.OpIsNull, Column: "c"},
		{Op: plan.OpBetween, Column: "d", Args: []any{3, 4}},
	}
	if !ok || fmt.Sprint(c) != fmt.Sprint(want) {
		t.Errorf("Comparisons = %v, %v, want %v", c, ok, want)
	}
	for name, p := range map[string]db.Predicate{
		"zero": {}, "invalid": db.Eq("a b", 1), "or": db.Or(db.Eq("a", 1), db.Eq("b", 1)), "not": db.Not(db.Eq("a", 1)),
		"like": db.Like("a", "x"), "column": db.Eq("a", db.Col("b")), "raw": db.Cond(db.Raw("1 = 1")),
		"nested": db.And(db.Eq("a", 1), db.Or(db.Eq("a", 1))),
	} {
		if _, ok := p.Comparisons(); ok {
			t.Errorf("%s: Comparisons accepted it", name)
		}
	}
}

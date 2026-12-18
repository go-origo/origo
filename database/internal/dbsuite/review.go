package dbsuite

import (
	"context"
	"slices"
	"testing"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
)

type Category struct {
	ID         int64
	ParentID   *int64
	Name       string
	Children   []Category `model:"has_many,foreign_key=parent_id"`
	ChildCount int64      `model:"count=children"`
}

func categoryIDs(cs []Category) []int64 {
	ids := make([]int64, len(cs))
	for i, c := range cs {
		ids[i] = c.ID
	}
	return ids
}

// Self relations correlate child and parent rows (A1); an aggregate alias
// named after its column (C1) and a limited eager load ordered by a
// qualified column (M5) run on PostgreSQL.
func testSelfRelationAndReviewedSQL(t *testing.T, tg Target) {
	p := newRel(t, tg, 2)
	err := p.Run(func(ctx context.Context) error {
		if _, err := db.Exec(ctx, `CREATE TABLE categories (id bigint PRIMARY KEY, parent_id bigint REFERENCES categories(id), name text NOT NULL)`); err != nil {
			return err
		}
		if _, err := db.Exec(ctx, `INSERT INTO categories VALUES (1, NULL, 'c1'), (2, 1, 'c2'), (3, 1, 'c3'), (4, 2, 'c4')`); err != nil {
			return err
		}
		has, err := model.Query[Category]().Has("children").OrderBy("id").Get(ctx)
		if err != nil {
			return err
		}
		if got := categoryIDs(has); !slices.Equal(got, []int64{1, 2}) {
			t.Errorf("Has(children) = %v", got)
		}
		lacks, err := model.Query[Category]().DoesntHave("children").OrderBy("id").Get(ctx)
		if err != nil {
			return err
		}
		if got := categoryIDs(lacks); !slices.Equal(got, []int64{3, 4}) {
			t.Errorf("DoesntHave(children) = %v", got)
		}
		where, err := model.Query[Category]().WhereHas("children", db.Eq("categories.name", "c4")).Get(ctx)
		if err != nil {
			return err
		}
		if got := categoryIDs(where); !slices.Equal(got, []int64{2}) {
			t.Errorf("WhereHas = %v", got)
		}
		// A table subquery in WhereHas sees the child by its table name,
		// unless it reads that table itself.
		if _, err := db.Exec(ctx, `CREATE TABLE cat_tags (cat_id bigint NOT NULL, tag text NOT NULL)`); err != nil {
			return err
		}
		if _, err := db.Exec(ctx, `INSERT INTO cat_tags VALUES (4, 'hot')`); err != nil {
			return err
		}
		tagged := db.Table("cat_tags").Where(db.Eq("cat_tags.cat_id", db.Col("categories.id")), db.Eq("cat_tags.tag", "hot"))
		nested, err := model.Query[Category]().WhereHas("children", db.ExistsQuery(tagged)).Get(ctx)
		if err != nil {
			return err
		}
		if got := categoryIDs(nested); !slices.Equal(got, []int64{2}) {
			t.Errorf("WhereHas with a correlated subquery = %v", got)
		}
		own := db.Table("categories").Select("id").Where(db.Eq("categories.name", "c3"))
		shadowed, err := model.Query[Category]().WhereHas("children", db.InQuery("id", own)).Get(ctx)
		if err != nil {
			return err
		}
		if got := categoryIDs(shadowed); !slices.Equal(got, []int64{1}) {
			t.Errorf("WhereHas with a subquery on the same table = %v", got)
		}
		// Each UNION branch resolves categories in its own scope.
		ids := tagged.Select("cat_id")
		for _, sub := range []db.Builder{ids.Union(own), own.UnionAll(ids)} {
			parents, err := model.Query[Category]().WhereHas("children", db.InQuery("id", sub)).OrderBy("id").Get(ctx)
			if err != nil {
				return err
			}
			if got := categoryIDs(parents); !slices.Equal(got, []int64{1, 2}) {
				t.Errorf("WhereHas with a correlated union = %v", got)
			}
		}
		deep, err := model.Query[Category]().Has("children.children").Get(ctx)
		if err != nil {
			return err
		}
		if got := categoryIDs(deep); !slices.Equal(got, []int64{1}) {
			t.Errorf("Has(children.children) = %v", got)
		}
		counted, err := model.Query[Category]().WithCount("children").OrderBy("id").Get(ctx)
		if err != nil {
			return err
		}
		var counts []int64
		for _, c := range counted {
			counts = append(counts, c.ChildCount)
		}
		if !slices.Equal(counts, []int64{2, 1, 0, 0}) {
			t.Errorf("WithCount = %v", counts)
		}

		if _, err := seedRel(ctx); err != nil {
			return err
		}
		var sums []struct {
			UserID int64
			Votes  int64
		}
		if err := db.Table("articles").Select("user_id").SelectSum("votes", "votes").
			GroupBy("user_id").Having(db.GT("votes", 5)).OrderBy("user_id").Get(ctx, &sums); err != nil {
			return err
		}
		if len(sums) != 2 || sums[0].Votes != 10 || sums[1].Votes != 20 {
			t.Errorf("sums = %+v", sums)
		}
		top, err := model.Query[User]().
			WithQuery("articles", model.Query[Article]().OrderByDesc("articles.votes").Limit(1)).
			OrderBy("id").Get(ctx)
		if err != nil {
			return err
		}
		if len(top) != 2 || len(top[0].Articles) != 1 || top[0].Articles[0].Title != "Second Post" {
			t.Errorf("limited eager = %+v", top)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

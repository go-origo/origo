package dbsuite

import (
	"context"
	"slices"
	"sync"
	"testing"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
)

// The consumer examples of the #42 design, run as tests on articles.

type summary struct {
	ID    int64
	Title string
}

func testConsumerThreeLevels(t *testing.T, tg Target) {
	p := newRel(t, tg, 2)
	err := p.Run(func(ctx context.Context) error {
		if _, err := seedRel(ctx); err != nil {
			return err
		}
		var raw, built []summary
		if err := db.Select(ctx, &raw,
			"SELECT id, title FROM articles WHERE deleted_at IS NULL AND votes >= $1 ORDER BY id", int64(10)); err != nil {
			return err
		}
		if err := db.Table("articles").Select("id", "title").
			Where(db.IsNull("deleted_at"), db.GTE("votes", 10)).OrderBy("id").Get(ctx, &built); err != nil {
			return err
		}
		arts, err := model.Query[Article]().Where(db.GTE("votes", 10)).OrderBy("id").With("user", "comments").Get(ctx)
		if err != nil {
			return err
		}
		viaModel := make([]summary, len(arts))
		for i, a := range arts {
			viaModel[i] = summary{a.ID, a.Title}
			if a.User == nil || a.User.ID != a.UserID || len(a.Comments) == 0 {
				t.Errorf("edges of %d: %+v", a.ID, a)
			}
		}
		if len(raw) != 2 || !slices.Equal(raw, built) || !slices.Equal(raw, viaModel) {
			t.Errorf("raw %v, table %v, model %v", raw, built, viaModel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func testConsumerBranchesAndReport(t *testing.T, tg Target) {
	p := newRel(t, tg, 4)
	err := p.Run(func(ctx context.Context) error {
		if _, err := seedRel(ctx); err != nil {
			return err
		}
		if _, _, err := model.FirstOrCreate[User](ctx, db.Values{"email": "lone@example.com"}, db.Values{"name": "Lone"}); err != nil {
			return err
		}
		base := model.Query[Article]()
		popular := base.Where(db.GTE("votes", 10))
		recent := base.OrderByDesc("created_at").OrderByDesc("id")
		var wg sync.WaitGroup
		var nPopular int64
		var page db.SimplePaginator[Article]
		var errs [2]error
		wg.Go(func() { nPopular, errs[0] = popular.Count(ctx) })
		wg.Go(func() { page, errs[1] = recent.SimplePaginate(ctx, db.Page(1, 15)) })
		wg.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatal(errs)
		}
		if nAll, err := base.Count(ctx); err != nil || nAll != 3 || nPopular != 2 || len(page.Data) != 3 || page.HasMore {
			t.Errorf("all %d, popular %d, page %+v, %v", nAll, nPopular, page, err)
		}

		type AuthorStats struct {
			AuthorID int64
			Name     string
			Articles int64
		}
		var stats []AuthorStats
		if err := db.Table("users").
			SelectAs("users.id", "author_id").
			Select("users.name").
			SelectCount("articles.id", "articles").
			LeftJoin("articles", "articles.user_id", "users.id").
			GroupBy("users.id", "users.name").
			OrderByDesc("articles").OrderBy("users.id").
			Get(ctx, &stats); err != nil {
			return err
		}
		want := []AuthorStats{{1, "Ada", 2}, {2, "Bob", 1}, {3, "Lone", 0}}
		if !slices.Equal(stats, want) {
			t.Errorf("stats = %+v", stats)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func testConsumerRawFragments(t *testing.T, tg Target) {
	p := newRel(t, tg, 2)
	err := p.Run(func(ctx context.Context) error {
		users, err := seedRel(ctx)
		if err != nil {
			return err
		}
		type heat struct {
			Title string
			Heat  string
		}
		var rows []heat
		q := db.Table("articles").
			Select("title").
			SelectRaw(db.Raw("CASE WHEN votes >= ? THEN 'hot' ELSE ? END", int64(10), "cold"), "heat").
			WhereRaw(db.Raw("lower(title) LIKE ?", "%post")).
			OrderByRaw(db.Raw("CASE WHEN user_id = ? THEN 0 ELSE 1 END", users[1].ID)).
			OrderByDesc("id")
		if err := q.Get(ctx, &rows); err != nil {
			return err
		}
		want := []heat{{"Third Post", "hot"}, {"Second Post", "hot"}, {"First Post", "cold"}}
		if !slices.Equal(rows, want) {
			t.Errorf("table rows = %+v, want %+v", rows, want)
		}

		type score struct {
			UserID int64
			Score  int64
		}
		var scores []score
		if err := db.Table("articles").
			Select("user_id").
			SelectRaw(db.Raw("SUM(CASE WHEN votes > ? THEN votes ELSE 0 END)", int64(0)), "score").
			GroupBy("user_id").
			Having(db.GTE("score", 15)).
			Get(ctx, &scores); err != nil {
			return err
		}
		if want := []score{{users[1].ID, 20}}; !slices.Equal(scores, want) {
			t.Errorf("scores = %+v, want %+v", scores, want)
		}

		arts, err := model.Query[Article]().
			WhereRaw(db.Raw("votes % ? = 0", int64(20))).
			Has("comments").
			OrderByRawDesc(db.Raw("votes")).
			Get(ctx)
		if err != nil {
			return err
		}
		if len(arts) != 2 || arts[0].Title != "Third Post" || arts[1].Title != "First Post" {
			t.Errorf("model rows = %+v", arts)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

package dbsuite

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/schema"
)

type User struct {
	ID            int64
	Name          string
	Email         string
	CreatedAt     time.Time
	UpdatedAt     time.Time
	Profile       *Profile  `model:"has_one"`
	Articles      []Article `model:"has_many"`
	Roles         []Role    `model:"belongs_to_many"`
	ArticlesCount int64     `model:"count=articles"`
}

type Profile struct {
	ID     int64
	UserID int64
	Bio    string
}

type Article struct {
	ID        int64
	UserID    int64
	Title     string
	Slug      string
	Votes     int64
	CreatedAt time.Time
	UpdatedAt time.Time
	DeletedAt model.DeletedAt
	User      *User     `model:"belongs_to"`
	Comments  []Comment `model:"has_many"`

	events *[]string
}

func (a *Article) BeforeCreate(context.Context) error {
	if a.Title == "forbidden" {
		return errors.New("forbidden title")
	}
	a.Slug = strings.ReplaceAll(strings.ToLower(a.Title), " ", "-")
	return nil
}

func (a *Article) AfterDelete(context.Context) error {
	if a.events != nil {
		*a.events = append(*a.events, "deleted "+a.Title)
	}
	return nil
}

type Comment struct {
	ID        int64
	ArticleID int64
	Body      string
}

type Role struct {
	ID   int64
	Name string
}

// newRel adds the relationship tables to a NewApp database, through package
// schema.
func newRel(t *testing.T, tg Target, maxConns int, configure ...func(*origo.Config)) *App {
	t.Helper()
	p := NewApp(t, tg, maxConns, configure...)
	if err := p.Run(func(ctx context.Context) error {
		steps := []func() error{
			func() error {
				return schema.Create(ctx, "users", func(t *schema.Blueprint) {
					t.ID()
					t.String("name")
					t.String("email").Unique()
					t.Timestamps()
				})
			},
			func() error {
				return schema.Create(ctx, "profiles", func(t *schema.Blueprint) {
					t.ID()
					t.ForeignID("user_id").Constrained().CascadeOnDelete()
					t.Text("bio").Default("")
				})
			},
			func() error {
				return schema.Create(ctx, "articles", func(t *schema.Blueprint) {
					t.ID()
					t.ForeignID("user_id").Constrained()
					t.String("title")
					t.String("slug")
					t.BigInteger("votes").Default(0)
					t.Timestamps()
					t.SoftDeletes()
					t.Index("user_id", "created_at")
				})
			},
			func() error {
				return schema.Create(ctx, "comments", func(t *schema.Blueprint) {
					t.ID()
					t.ForeignID("article_id").Constrained().CascadeOnDelete()
					t.Text("body")
				})
			},
			func() error {
				return schema.Create(ctx, "roles", func(t *schema.Blueprint) {
					t.ID()
					t.String("name").Unique()
				})
			},
			func() error {
				return schema.Create(ctx, "role_user", func(t *schema.Blueprint) {
					t.ForeignID("role_id").Constrained().CascadeOnDelete()
					t.ForeignID("user_id").Constrained().CascadeOnDelete()
					t.UniqueIndex("role_id", "user_id")
				})
			},
		}
		for _, s := range steps {
			if err := s(); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return p
}

// seedRel creates two users, a profile, three articles and comments.
func seedRel(ctx context.Context) ([]User, error) {
	users := []User{{Name: "Ada", Email: "ada@example.com"}, {Name: "Bob", Email: "bob@example.com"}}
	if err := model.CreateMany(ctx, users); err != nil {
		return nil, err
	}
	if err := model.CreateRelated(ctx, &users[0], "profile", &Profile{Bio: "math"}); err != nil {
		return nil, err
	}
	for i, title := range []string{"First Post", "Second Post", "Third Post"} {
		a := Article{Title: title, Votes: int64(i * 10)}
		if err := model.CreateRelated(ctx, &users[i/2], "articles", &a); err != nil {
			return nil, err
		}
		for j := range i + 1 {
			if err := model.CreateRelated(ctx, &a, "comments", &Comment{Body: fmt.Sprint(title, " #", j)}); err != nil {
				return nil, err
			}
		}
	}
	return users, nil
}

func testModelRelations(t *testing.T, tg Target) {
	p := newRel(t, tg, 2)
	err := p.Run(func(ctx context.Context) error {
		users, err := seedRel(ctx)
		if err != nil {
			return err
		}
		roles := []Role{{Name: "admin"}, {Name: "editor"}, {Name: "viewer"}}
		if err := model.CreateMany(ctx, roles); err != nil {
			return err
		}
		if err := model.Attach(ctx, &users[0], "roles", roles[0].ID, roles[1].ID); err != nil {
			return err
		}
		// A repeated attach is a no-op.
		if err := model.Attach(ctx, &users[0], "roles", roles[0].ID); err != nil {
			return err
		}
		if err := model.Sync(ctx, &users[1], "roles", roles[2].ID); err != nil {
			return err
		}
		got, err := model.Query[User]().
			With("profile", "articles.comments", "roles").
			WithCount("articles").
			OrderBy("id").Get(ctx)
		if err != nil {
			return err
		}
		if len(got) != 2 || got[0].Profile == nil || got[0].Profile.Bio != "math" || got[1].Profile != nil {
			t.Errorf("profiles: %+v", got)
		}
		if len(got[0].Articles) != 2 || len(got[1].Articles) != 1 || got[0].ArticlesCount != 2 || got[1].ArticlesCount != 1 {
			t.Errorf("articles: %+v", got)
		}
		if n := len(got[0].Articles[1].Comments); n != 2 {
			t.Errorf("nested comments = %d", n)
		}
		if len(got[0].Roles) != 2 || len(got[1].Roles) != 1 || got[1].Roles[0].Name != "viewer" {
			t.Errorf("roles: %+v %+v", got[0].Roles, got[1].Roles)
		}
		if got[1].Articles[0].Slug != "third-post" {
			t.Errorf("BeforeCreate did not run: %+v", got[1].Articles[0])
		}

		// Constrained eager load: one top article per user.
		top, err := model.Query[User]().
			WithQuery("articles", model.Query[Article]().OrderByDesc("votes").Limit(1)).
			OrderBy("id").Get(ctx)
		if err != nil {
			return err
		}
		if len(top[0].Articles) != 1 || top[0].Articles[0].Title != "Second Post" || len(top[1].Articles) != 1 {
			t.Errorf("limited eager: %+v", top)
		}

		withPopular, err := model.Query[User]().WhereHas("articles", db.GTE("votes", 20)).Get(ctx)
		if err != nil || len(withPopular) != 1 || withPopular[0].Name != "Bob" {
			t.Errorf("WhereHas: %v %+v", err, withPopular)
		}
		noProfile, err := model.Query[User]().DoesntHave("profile").Get(ctx)
		if err != nil || len(noProfile) != 1 || noProfile[0].Name != "Bob" {
			t.Errorf("DoesntHave: %v %+v", err, noProfile)
		}
		deep, err := model.Query[User]().Has("articles.comments").Count(ctx)
		if err != nil || deep != 2 {
			t.Errorf("nested Has: %v %d", err, deep)
		}

		// Belongs-to, with a shared parent pointer.
		arts, err := model.Query[Article]().With("user").OrderBy("id").Get(ctx)
		if err != nil {
			return err
		}
		if arts[0].User == nil || arts[0].User != arts[1].User || arts[2].User.Name != "Bob" {
			t.Errorf("belongs_to: %+v", arts)
		}
		a := arts[0]
		a.User = nil
		if err := model.Load(ctx, &a, "user", "comments"); err != nil || a.User == nil || len(a.Comments) != 1 {
			t.Errorf("Load: %v %+v", err, a)
		}
		if err := model.Associate(&a, "user", &users[1]); err != nil || a.UserID != users[1].ID {
			t.Errorf("Associate: %v %d", err, a.UserID)
		}

		if err := model.Detach(ctx, &users[0], "roles", roles[0].ID); err != nil {
			return err
		}
		if err := model.Sync[User, int64](ctx, &users[1], "roles"); err != nil {
			return err
		}
		n, err := db.Table("role_user").Count(ctx)
		if err != nil || n != 1 {
			t.Errorf("pivot rows = %d, %v", n, err)
		}

		// A variable, so that origo check, which reports a misspelled
		// constant relation, leaves this deliberate one to the runtime.
		misspelled := "artciles"
		if _, err := model.Query[User]().With(misspelled).Get(ctx); !errors.Is(err, db.ErrUnknownRelation) ||
			!strings.Contains(err.Error(), "articles") {
			t.Errorf("unknown relation: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func testSoftDeleteHooksAndWrites(t *testing.T, tg Target) {
	p := newRel(t, tg, 2)
	err := p.Run(func(ctx context.Context) error {
		users, err := seedRel(ctx)
		if err != nil {
			return err
		}
		if err := model.Create(ctx, &Article{UserID: users[0].ID, Title: "forbidden"}); err == nil {
			t.Error("BeforeCreate error ignored")
		}
		if n, _ := model.Query[Article]().Where(db.Eq("title", "forbidden")).Count(ctx); n != 0 {
			t.Error("a failed hook kept the row")
		}

		var events []string
		a, err := model.Query[Article]().Where(db.Eq("title", "First Post")).Sole(ctx)
		if err != nil {
			return err
		}
		a.events = &events
		if err := model.Delete(ctx, &a); err != nil {
			return err
		}
		if !a.DeletedAt.Valid || len(events) != 1 {
			t.Errorf("soft delete: %+v %v", a.DeletedAt, events)
		}
		if n, _ := model.Query[Article]().Count(ctx); n != 2 {
			t.Errorf("visible = %d", n)
		}
		if n, _ := model.Query[Article]().WithTrashed().Count(ctx); n != 3 {
			t.Errorf("with trashed = %d", n)
		}
		if n, _ := model.Query[Article]().OnlyTrashed().Count(ctx); n != 1 {
			t.Errorf("only trashed = %d", n)
		}
		if _, err := model.Find[Article](ctx, a.ID); !errors.Is(err, db.ErrNotFound) {
			t.Errorf("Find of a trashed record: %v", err)
		}
		if err := model.Restore(ctx, &a); err != nil || a.DeletedAt.Valid {
			t.Errorf("restore: %v", err)
		}
		if n, err := model.Query[Article]().Where(db.GT("votes", 5)).Delete(ctx); err != nil || n != 2 {
			t.Errorf("bulk soft delete: %d %v", n, err)
		}
		if n, err := model.Query[Article]().OnlyTrashed().Where(db.GT("votes", 5)).Restore(ctx); err != nil || n != 2 {
			t.Errorf("bulk restore: %d %v", n, err)
		}
		if err := model.ForceDelete(ctx, &a); err != nil {
			return err
		}
		if n, _ := model.Query[Article]().WithTrashed().Count(ctx); n != 2 {
			t.Errorf("after force delete = %d", n)
		}
		if _, err := model.Query[Article]().Delete(ctx); !errors.Is(err, db.ErrMissingWhere) {
			t.Errorf("global delete: %v", err)
		}

		// Increment, Patch, Upsert, FirstOrCreate.
		b, err := model.Query[Article]().OrderBy("id").First(ctx)
		if err != nil {
			return err
		}
		before := b.UpdatedAt
		if err := model.Increment(ctx, &b, "votes", 5); err != nil || b.Votes != 15 || !b.UpdatedAt.After(before) && !b.UpdatedAt.Equal(before) {
			t.Errorf("increment: %v %+v", err, b)
		}
		type articlePatch struct {
			Title core.Sometimes[string] `db:"title"`
			Votes core.Sometimes[int64]  `db:"votes"`
		}
		if err := model.Patch(ctx, &b, articlePatch{Votes: core.Some[int64](0)}); err != nil || b.Votes != 0 || b.Title != "Second Post" {
			t.Errorf("patch: %v %+v", err, b)
		}
		u := User{Name: "Ada Lovelace", Email: "ada@example.com"}
		if err := model.Upsert(ctx, &u, db.Conflict("email"), db.UpdateColumns("name")); err != nil || u.ID != users[0].ID {
			t.Errorf("upsert: %v %+v", err, u)
		}
		c, created, err := model.FirstOrCreate[User](ctx, db.Values{"email": "cy@example.com"}, db.Values{"name": "Cy"})
		if err != nil || !created || c.Name != "Cy" {
			t.Errorf("FirstOrCreate: %v %v %+v", err, created, c)
		}
		c2, created, err := model.FirstOrCreate[User](ctx, db.Values{"email": "cy@example.com"}, db.Values{"name": "Other"})
		if err != nil || created || c2.ID != c.ID {
			t.Errorf("FirstOrCreate again: %v %v %+v", err, created, c2)
		}
		many, err := model.FindMany[User](ctx, c.ID, users[0].ID, c.ID)
		if err != nil || len(many) != 2 || many[0].ID != c.ID {
			t.Errorf("FindMany: %v %+v", err, many)
		}
		if err := model.InsertMany(ctx, []Role{{Name: "a"}, {Name: "b"}}); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func testPaginationAndIterators(t *testing.T, tg Target) {
	p := newRel(t, tg, 1)
	err := p.Run(func(ctx context.Context) error {
		users := make([]User, 25)
		for i := range users {
			users[i] = User{Name: fmt.Sprintf("u%02d", i), Email: fmt.Sprintf("u%02d@example.com", i)}
		}
		if err := model.CreateMany(ctx, users); err != nil {
			return err
		}
		page, err := model.Query[User]().OrderBy("name").Paginate(ctx, db.Page(3, 10))
		if err != nil {
			return err
		}
		if page.Total != 25 || page.LastPage != 3 || len(page.Data) != 5 || page.Data[0].Name != "u20" {
			t.Errorf("paginate: %+v", page)
		}
		simple, err := model.Query[User]().OrderBy("name").SimplePaginate(ctx, db.Page(1, 10))
		if err != nil || !simple.HasMore || len(simple.Data) != 10 {
			t.Errorf("simple: %v %+v", err, simple)
		}
		if _, err := db.Paginate[User](ctx, db.Table("users"), db.Page(1, 10)); err == nil {
			t.Error("unordered table pagination accepted")
		}
		if _, err := model.Query[User]().OnlyTrashed().Count(ctx); err == nil {
			t.Error("OnlyTrashed on a model without DeletedAt accepted")
		}
		if _, err := model.Query[User]().OrderBy("name").Paginate(ctx, db.Page(1, 5000)); err == nil {
			t.Error("oversized page accepted")
		}

		var seen []string
		token := ""
		for range 10 {
			cp, err := model.Query[User]().OrderByDesc("name").CursorPaginate(ctx, db.Cursor(token, 7))
			if err != nil {
				return err
			}
			for _, u := range cp.Data {
				seen = append(seen, u.Name)
			}
			if !cp.HasMore {
				break
			}
			token = cp.NextCursor
		}
		if len(seen) != 25 || seen[0] != "u24" || !slices.IsSortedFunc(seen, func(a, b string) int { return strings.Compare(b, a) }) {
			t.Errorf("cursor pages: %v", seen)
		}
		if _, err := model.Query[User]().OrderBy("name").CursorPaginate(ctx, db.Cursor(token, 7)); err == nil {
			t.Error("a cursor reused with another order was accepted")
		}
		if _, err := model.Query[User]().OrderBy("name").CursorPaginate(ctx, db.Cursor("!!", 7)); err == nil {
			t.Error("a forged cursor was accepted")
		}

		total := 0
		for chunk, err := range model.Query[User]().OrderBy("id").Chunk(ctx, 10) {
			if err != nil {
				return err
			}
			total += len(chunk)
		}
		lazy := 0
		for _, err := range model.Query[User]().LazyByID(ctx, 4) {
			if err != nil {
				return err
			}
			lazy++
		}
		if total != 25 || lazy != 25 {
			t.Errorf("chunk %d, lazy %d", total, lazy)
		}
		// Breaking out of a cursor releases the only connection.
		for _, err := range model.Query[User]().Cursor(ctx) {
			if err != nil {
				return err
			}
			break
		}
		if n, err := model.Query[User]().Count(ctx); err != nil || n != 25 {
			t.Errorf("after break: %d %v", n, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func testTableBuilderAdvanced(t *testing.T, tg Target) {
	p := newRel(t, tg, 2)
	err := p.Run(func(ctx context.Context) error {
		if _, err := seedRel(ctx); err != nil {
			return err
		}
		type row struct {
			Name  string
			Total int64
		}
		var rows []row
		if err := db.Table("users").
			Join("articles", "articles.user_id", "users.id").
			Select("users.name").SelectCount("articles.id", "total").
			GroupBy("users.name").Having(db.GT("total", 1)).
			Get(ctx, &rows); err != nil {
			return err
		}
		if len(rows) != 1 || rows[0].Name != "Ada" || rows[0].Total != 2 {
			t.Errorf("join/group/having: %+v", rows)
		}
		names, err := db.Pluck[string](ctx, db.Table("users").Where(
			db.InQuery("id", db.Table("articles").Select("user_id").Where(db.GTE("votes", 20)))).OrderBy("name"), "name")
		if err != nil || !slices.Equal(names, []string{"Bob"}) {
			t.Errorf("in subquery: %v %v", err, names)
		}
		sum, err := db.Sum[int64](ctx, db.Table("articles"), "votes")
		if err != nil || sum == nil || *sum != 30 {
			t.Errorf("sum: %v %v", err, sum)
		}
		var titles []string
		if err := db.Table("articles").Select("title").Where(db.Eq("votes", 0)).
			Union(db.Table("articles").Select("title").Where(db.Eq("votes", 20))).
			OrderBy("title").Get(ctx, &titles); err != nil {
			return err
		}
		if !slices.Equal(titles, []string{"First Post", "Third Post"}) {
			t.Errorf("union: %v", titles)
		}
		if err := db.Table("users").Join("articles", "user_id", "id").Get(ctx, &rows); !errors.Is(err, db.ErrInvalidQuery) &&
			!errors.Is(err, db.ErrUnknownColumn) {
			t.Errorf("unqualified join columns: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

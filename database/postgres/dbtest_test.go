package postgres_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/factory"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/postgres"
	"github.com/go-origo/origo/database/schema"
)

var (
	userFactory = factory.New(func(f *factory.Faker) User {
		return User{Name: f.Name(), Email: f.Unique().Email()}
	})
	articleFactory = factory.New(func(f *factory.Faker) Article {
		return Article{Title: f.Sentence(3), Votes: int64(f.Int(0, 100))}
	})
	commentFactory = factory.New(func(f *factory.Faker) Comment { return Comment{Body: f.Sentence(6)} })
)

// isolated returns an app on a dbtest schema with the relationship tables.
func isolated(t *testing.T) (*core.App, *dbtest.DB) {
	t.Helper()
	dsn := testDSN(t)
	opts, d := dbtest.Isolate(t, origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"DATABASE_URL": dsn}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[db.Config](cfg)
			c.Drivers = []db.Driver{postgres.Driver}
			c.MaxConnections = 2
		},
	})
	app, err := origo.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	if err := d.Setup(func(ctx context.Context) error {
		for _, s := range []struct {
			name string
			def  func(*schema.Blueprint)
		}{
			{"users", func(t *schema.Blueprint) { t.ID(); t.String("name"); t.String("email").Unique(); t.Timestamps() }},
			{"articles", func(t *schema.Blueprint) {
				t.ID()
				t.ForeignID("user_id").Constrained()
				t.String("title")
				t.String("slug")
				t.BigInteger("votes").Default(0)
				t.Timestamps()
				t.SoftDeletes()
			}},
			{"comments", func(t *schema.Blueprint) { t.ID(); t.ForeignID("article_id").Constrained(); t.Text("body") }},
		} {
			if err := schema.Create(ctx, s.name, s.def); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return app, d
}

func TestFactoryGraphAndQueryCounts(t *testing.T) {
	_, d := isolated(t)
	var users []User
	if err := d.Setup(func(ctx context.Context) (err error) {
		users, err = userFactory.Has("articles", 2, articleFactory.Has("comments", 3, commentFactory)).CreateMany(ctx, 3)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(users) != 3 || users[0].ID == 0 {
		t.Fatalf("users = %+v", users)
	}
	if err := d.Run(func(ctx context.Context) error {
		got, err := model.Query[User]().With("articles.comments").Get(ctx)
		if err != nil {
			return err
		}
		if len(got) != 3 || len(got[2].Articles) != 2 || len(got[2].Articles[1].Comments) != 3 {
			t.Errorf("graph: %+v", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// One query per level, not per parent; the command's own transaction
	// statements count apart.
	if s := d.Stats(); s.Selects != 3 || s.Writes != 0 {
		t.Fatalf("stats = %+v", s)
	}

	// For creates the parent; a failing AfterCreating rolls back the graph.
	d.Reset()
	boom := errors.New("boom")
	err := d.Run(func(ctx context.Context) error {
		_, err := articleFactory.For("user", userFactory).
			AfterCreating(func(context.Context, *Article) error { return boom }).CreateMany(ctx, 2)
		return err
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if s := d.Stats(); s.Transactions == 0 || !slices.Contains(s.Statements, "ROLLBACK") {
		t.Fatalf("the rolled back transaction is not recorded: %+v", s)
	}
	var n int64
	if err := d.Run(func(ctx context.Context) error { return db.SelectOne(ctx, &n, "SELECT count(*) FROM users") }); err != nil || n != 3 {
		t.Fatalf("users after rollback = %d, %v", n, err)
	}
	// Recycle and InsertMany.
	if err := d.Run(func(ctx context.Context) error {
		return articleFactory.Recycle("user", &users[0]).InsertMany(ctx, 5)
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.Run(func(ctx context.Context) error {
		return db.SelectOne(ctx, &n, "SELECT count(*) FROM articles WHERE user_id = $1", users[0].ID)
	}); err != nil || n != 7 {
		t.Fatalf("recycled = %d, %v", n, err)
	}
}

func TestIsolatedAppsInParallel(t *testing.T) {
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			t.Run("app", func(t *testing.T) {
				_, d := isolated(t)
				if err := d.Run(func(ctx context.Context) error {
					_, err := userFactory.CreateMany(ctx, i+1)
					return err
				}); err != nil {
					t.Error(err)
					return
				}
				var n int64
				if err := d.Run(func(ctx context.Context) error { return db.SelectOne(ctx, &n, "SELECT count(*) FROM users") }); err != nil || n != int64(i+1) {
					t.Errorf("app %d sees %d users: %v", i, n, err)
				}
			})
		})
	}
	wg.Wait()
}

package dbsuite

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/internal/observe"
	"github.com/go-origo/origo/internal/observetest"
)

type observerConfig struct{ recorder *observetest.Recorder }

// The module observes the apps of the suite that give it a recorder.
var _ = origo.Register(origo.Module[observerConfig, observerConfig]{
	Name:  "dbsuiteobserver",
	Start: func(c observerConfig) (observerConfig, error) { return c, nil },
	Observe: func(c observerConfig) observe.Observer {
		if c.recorder == nil {
			return nil
		}
		return c.recorder
	},
})

// reports is what the listener and the observer of an app got.
type reports struct {
	queries  []db.ExecutedQuery
	observer observetest.Recorder
}

func (r *reports) configure(cfg *origo.Config) {
	origo.Section[observerConfig](cfg).recorder = &r.observer
	origo.Section[db.Config](cfg).QueryListener = func(_ context.Context, q db.ExecutedQuery) { r.queries = append(r.queries, q) }
}

// check runs f in ctx, and fails unless the listener gets exactly the SQL of want
// and the observer an op for each, one after the other in the running command.
func (r *reports) check(t *testing.T, ctx context.Context, name string, f func(context.Context) error, want ...string) {
	t.Helper()
	r.queries = nil
	r.observer.Take()
	if err := f(ctx); err != nil {
		t.Errorf("%s: %v", name, err)
	}
	dialect, err := db.DialectOf(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, q := range r.queries {
		got = append(got, q.SQL)
		if q.ErrorClass != "" || q.Duration <= 0 || q.Dialect != dialect || q.Connection != "default" {
			t.Errorf("%s: reported %+v", name, q)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s: the listener got\n%s\nwant\n%s", name, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var ops []string
	for _, sql := range want {
		op := "query " + strings.ToUpper(sql[:strings.IndexByte(sql+" ", ' ')])
		ops = append(ops, "  > "+op, "  < "+op+" sql="+sql+" dialect="+dialect.String()+" connection=default")
	}
	if seen := r.observer.Take(); !slices.Equal(seen, ops) {
		t.Errorf("%s: the observer got\n%s\nwant\n%s", name, strings.Join(seen, "\n"), strings.Join(ops, "\n"))
	}
}

func testQueryListenerAndObserver(t *testing.T, tg Target) {
	r := &reports{}
	p := newRel(t, tg, 1, r.configure)
	err := p.Run(func(ctx context.Context) error {
		if _, err := seedRel(ctx); err != nil {
			return err
		}
		roles := db.Table("roles")
		admin := roles.Where(db.Eq("name", "admin"))
		check := func(name string, f func(context.Context) error, want ...string) {
			t.Helper()
			r.check(t, ctx, name, f, want...)
		}
		check("insert", func(ctx context.Context) error {
			return roles.Insert(ctx, db.Values{"name": "admin"})
		},
			`INSERT INTO "roles" ("name") VALUES ($1)`)
		check("get", func(ctx context.Context) error {
			var rows []Role
			return admin.Get(ctx, &rows)
		},
			`SELECT * FROM "roles" WHERE "name" = $1`)
		check("count", func(ctx context.Context) error {
			_, err := admin.Count(ctx)
			return err
		},
			`SELECT COUNT(*) FROM "roles" WHERE "name" = $1`)
		check("exists", func(ctx context.Context) error {
			_, err := admin.Exists(ctx)
			return err
		},
			`SELECT EXISTS (SELECT 1 FROM "roles" WHERE "name" = $1)`)
		check("update", func(ctx context.Context) error {
			_, err := admin.Update(ctx, db.Values{"name": "owner"})
			return err
		},
			`UPDATE "roles" SET "name" = $1 WHERE "name" = $2`)
		check("increment", func(ctx context.Context) error {
			_, err := db.Table("articles").Where(db.Eq("id", 1)).Increment(ctx, "votes", 5)
			return err
		},
			`UPDATE "articles" SET "votes" = "votes" + $1 WHERE "id" = $2`)
		check("delete", func(ctx context.Context) error {
			_, err := admin.Delete(ctx)
			return err
		},
			`DELETE FROM "roles" WHERE "name" = $1`)
		check("raw", func(ctx context.Context) error {
			var n int64
			return db.SelectOne(ctx, &n, "SELECT count(*) FROM roles WHERE name = $1", "owner")
		},
			`SELECT count(*) FROM roles WHERE name = $1`)
		check("paginate", func(ctx context.Context) error {
			_, err := db.Paginate[Role](ctx, roles.OrderBy("id"), db.Page(1, 15))
			return err
		},
			`SELECT COUNT(*) FROM "roles"`,
			`SELECT * FROM "roles" ORDER BY "id" LIMIT $1 OFFSET $2`)
		check("stopped cursor", func(ctx context.Context) error {
			for _, err := range db.CursorRows[Role](ctx, roles) {
				return err
			}
			return errors.New("no rows")
		},
			`SELECT * FROM "roles"`)
		comment := Comment{ArticleID: 1, Body: "b"}
		check("create", func(ctx context.Context) error {
			return model.Create(ctx, &comment)
		},
			`INSERT INTO "comments" ("article_id", "body") VALUES ($1, $2) RETURNING "id", "article_id", "body"`)
		check("model update", func(ctx context.Context) error {
			return model.Update(ctx, &comment, db.Values{"body": "c"})
		},
			`UPDATE "comments" SET "body" = $1 WHERE "id" = $2 RETURNING "id", "article_id", "body"`)
		check("model delete", func(ctx context.Context) error {
			return model.Delete(ctx, &comment)
		},
			`DELETE FROM "comments" WHERE "id" = $1`)
		check("upsert", func(ctx context.Context) error {
			return model.Upsert(ctx, &User{Name: "Ada L", Email: "ada@example.com"}, db.Conflict("email"), db.UpdateColumns("name"))
		},
			`INSERT INTO "users" ("created_at", "email", "name", "updated_at") VALUES ($1, $2, $3, $4) ON CONFLICT ("email") DO UPDATE SET "name" = EXCLUDED."name", "updated_at" = $5 RETURNING "id", "name", "email", "created_at", "updated_at"`)
		check("eager load", func(ctx context.Context) error {
			_, err := model.Query[User]().With("articles.comments").OrderBy("id").Get(ctx)
			return err
		},
			`SELECT "id", "name", "email", "created_at", "updated_at" FROM "users" ORDER BY "id"`,
			`SELECT "articles"."id", "articles"."user_id", "articles"."title", "articles"."slug", "articles"."votes", "articles"."created_at", "articles"."updated_at", "articles"."deleted_at" FROM "articles" WHERE "articles"."user_id" IN ($1, $2) AND "articles"."deleted_at" IS NULL ORDER BY "articles"."id"`,
			`SELECT "comments"."id", "comments"."article_id", "comments"."body" FROM "comments" WHERE "comments"."article_id" IN ($1, $2, $3) ORDER BY "comments"."id"`)
		check("commit", func(ctx context.Context) error {
			return db.Transaction(ctx, func(ctx context.Context) error {
				return db.Transaction(ctx, func(ctx context.Context) error {
					_, err := admin.Delete(ctx)
					return err
				})
			})
		},
			`begin`,
			`SAVEPOINT origo_sp_1`,
			`DELETE FROM "roles" WHERE "name" = $1`,
			`RELEASE SAVEPOINT origo_sp_1`,
			`commit`)
		check("rollback", func(ctx context.Context) error {
			boom := errors.New("boom")
			err := db.Transaction(ctx, func(ctx context.Context) error {
				return db.Transaction(ctx, func(context.Context) error { return boom })
			})
			if errors.Is(err, boom) {
				return nil
			}
			return errors.Join(errors.New("the error was lost"), err)
		},
			`begin`,
			`SAVEPOINT origo_sp_1`,
			`ROLLBACK TO SAVEPOINT origo_sp_1`,
			`RELEASE SAVEPOINT origo_sp_1`,
			`rollback`)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The log has a line for each statement, a failed one too, and never a value.
func testQueryLog(t *testing.T, tg Target) {
	const secret = "hunter2"
	r := &reports{}
	p := NewApp(t, tg, 1, r.configure)
	var out bytes.Buffer
	old := slog.Default()
	defer slog.SetDefault(old)
	err := p.Run(func(ctx context.Context) error {
		slog.SetDefault(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})))
		defer slog.SetDefault(old)
		if err := model.Create(ctx, &Post{Title: secret}); err != nil {
			return err
		}
		if err := db.Table("posts").Insert(ctx, db.Values{"title": secret, "created_at": core.Now(ctx), "updated_at": core.Now(ctx)}); !errors.Is(err, db.ErrConflict) {
			t.Errorf("duplicate: %v", err)
		}
		if _, err := model.Query[Post]().Where(db.Eq("title", secret)).Get(ctx); err != nil {
			return err
		}
		var n int64
		if err := db.SelectOne(ctx, &n, "SELECT title FROM posts WHERE title = $1", secret); err == nil {
			t.Error("text scanned into an integer")
		}
		// A query that the timeout of its command cuts off.
		cut, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		if err := db.SelectOne(cut, &n, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n) SELECT count(*) FROM n"); err == nil {
			t.Error("an endless query ended")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	for i, want := range []string{"", ` error="SQLSTATE 23505"`, "", ` error="database error"`, ` error="deadline exceeded"`} {
		if len(lines) != 5 {
			t.Fatalf("%d lines, want 5:\n%s", len(lines), &out)
		}
		dialect, class, _ := strings.Cut(lines[i], " dialect=")
		if !strings.Contains(dialect, "level=DEBUG msg=query sql=") || !strings.Contains(dialect, " duration_ms=") || !strings.HasSuffix(class, want) || want == "" && strings.Contains(class, "error=") {
			t.Errorf("line %d: %s", i, lines[i])
		}
	}
	ops := strings.Join(r.observer.Take(), "\n")
	if strings.Contains(out.String(), secret) || strings.Contains(ops, secret) {
		t.Errorf("a bound value leaked into the log\n%s\nor the operations\n%s", &out, ops)
	}
	var classes []string
	for _, q := range r.queries {
		if strings.Contains(q.SQL+q.ErrorClass, secret) {
			t.Errorf("a bound value leaked into %+v", q)
		}
		classes = append(classes, q.ErrorClass)
	}
	if want := []string{"", "SQLSTATE 23505", "", "database error", "deadline exceeded"}; len(classes) < len(want) || !slices.Equal(classes[len(classes)-len(want):], want) {
		t.Errorf("the listener got the error classes %q, want %q at the end", classes, want)
	}
	if len(r.queries) < 2 || strings.Count(ops, " error=") != 3 {
		t.Errorf("the listener got %d queries; operations:\n%s", len(r.queries), ops)
	}
}

package sqlitetest

import (
	"context"
	"errors"
	"math"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/database/sqlite"
)

func rowCount(t *testing.T, ctx context.Context, table string) int64 {
	t.Helper()
	var r struct{ N int64 }
	if err := db.SelectOne(ctx, &r, `SELECT count(*) AS n FROM "`+table+`"`); err != nil {
		t.Fatal(err)
	}
	return r.N
}

func must(t *testing.T, errs ...error) {
	t.Helper()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

func exec(ctx context.Context, q string) error { _, err := db.Exec(ctx, q); return err }

func postsAndComments(t *testing.T, ctx context.Context) {
	t.Helper()
	must(t,
		schema.Create(ctx, "posts", func(b *schema.Blueprint) { b.ID(); b.Text("title") }),
		schema.Create(ctx, "comments", func(b *schema.Blueprint) {
			b.ID()
			b.ForeignID("post_id").Constrained().CascadeOnDelete()
		}),
		exec(ctx, `INSERT INTO posts (id, title) VALUES (1, 'hello')`),
		exec(ctx, `INSERT INTO comments (post_id) VALUES (1), (1), (1)`),
	)
}

// SQLite deletes the rows of a dropped table first, which cascades: Drop
// refuses a referenced table.
func TestDropRefusesReferencedTable(t *testing.T) {
	a := newApp(t, newFile(t), migrate.Options{})
	must(t, a.run(t, func(ctx context.Context) error {
		postsAndComments(t, ctx)
		for _, err := range []error{schema.Drop(ctx, "posts"), schema.DropIfExists(ctx, "Posts"), schema.Drop(ctx, "main.posts")} {
			if !errors.Is(err, db.ErrUnsupported) || !strings.Contains(err.Error(), "referenced by comments") {
				t.Errorf("Drop of a referenced table = %v", err)
			}
		}
		if n := rowCount(t, ctx, "comments"); n != 3 {
			t.Errorf("%d comments left, want 3", n)
		}
		// A table that references itself, and one nothing references.
		must(t, schema.Create(ctx, "nodes", func(b *schema.Blueprint) {
			b.ID()
			b.ForeignID("parent_id").Nullable().References("nodes", "id")
		}))
		return errors.Join(schema.Drop(ctx, "nodes"), schema.Drop(ctx, "comments"), schema.Drop(ctx, "posts"), schema.DropIfExists(ctx, "posts"))
	}))
}

// The rebuild the package doc of schema shows.
func TestRebuildReferencedTable(t *testing.T) {
	a := newApp(t, newFile(t), migrate.Options{})
	must(t, a.run(t, func(ctx context.Context) error {
		postsAndComments(t, ctx)
		_, err := migrate.Up(ctx, migrate.Options{Migrations: []migrate.Migration{{
			Name: "2026_01_01_000000_rebuild_posts",
			Run: func(ctx context.Context) error {
				return errors.Join(
					schema.Create(ctx, "posts_new", func(b *schema.Blueprint) { b.ID(); b.Text("title").Unique() }),
					exec(ctx, `INSERT INTO posts_new (id, title) SELECT id, title FROM posts`),
					schema.Create(ctx, "comments_new", func(b *schema.Blueprint) {
						b.ID()
						b.ForeignID("post_id").References("posts_new", "id").CascadeOnDelete()
					}),
					exec(ctx, `INSERT INTO comments_new (id, post_id) SELECT id, post_id FROM comments`),
					schema.Drop(ctx, "comments"),
					schema.Drop(ctx, "posts"),
					schema.Rename(ctx, "posts_new", "posts"),
					schema.Rename(ctx, "comments_new", "comments"),
				)
			},
		}}})
		must(t, err)
		if posts, comments := rowCount(t, ctx, "posts"), rowCount(t, ctx, "comments"); posts != 1 || comments != 3 {
			t.Errorf("%d posts and %d comments left, want 1 and 3", posts, comments)
		}
		// The foreign key followed the renames.
		if err := exec(ctx, `INSERT INTO comments (post_id) VALUES (99)`); err == nil {
			t.Error("the rebuilt foreign key accepts an unknown post")
		}
		must(t, exec(ctx, `DELETE FROM posts`))
		if n := rowCount(t, ctx, "comments"); n != 0 {
			t.Errorf("%d comments left after their post, want 0", n)
		}
		return nil
	}))
}

// Foreign key violations must be 23503, whatever the action.
func TestForeignKeyState(t *testing.T) {
	for _, restrict := range []bool{false, true} {
		t.Run(map[bool]string{false: "no action", true: "RestrictOnDelete"}[restrict], func(t *testing.T) {
			a := newApp(t, newFile(t), migrate.Options{})
			must(t, a.run(t, func(ctx context.Context) error {
				must(t,
					schema.Create(ctx, "posts", func(b *schema.Blueprint) { b.ID(); b.Text("title") }),
					schema.Create(ctx, "comments", func(b *schema.Blueprint) {
						b.ID()
						c := b.ForeignID("post_id").Constrained()
						if restrict {
							c.RestrictOnDelete()
						}
					}),
					exec(ctx, `INSERT INTO posts (id, title) VALUES (1, 'hello')`),
					exec(ctx, `INSERT INTO comments (post_id) VALUES (1)`),
				)
				err := exec(ctx, `DELETE FROM posts WHERE id = 1`)
				e, ok := errors.AsType[*db.Error](err)
				if !ok {
					t.Fatalf("error = %v", err)
				}
				if e.SQLState != "23503" {
					t.Errorf("SQLState = %q, want 23503", e.SQLState)
				}
				// A trigger of the app is not a foreign key violation.
				must(t, exec(ctx, `CREATE TRIGGER keep BEFORE DELETE ON comments BEGIN SELECT RAISE(ABORT, 'kept'); END`))
				if e, ok := errors.AsType[*db.Error](exec(ctx, `DELETE FROM comments`)); !ok || e.SQLState != "" {
					t.Errorf("RAISE in a trigger = %v", e)
				}
				return nil
			}))
		})
	}
}

// A lock file this user cannot write is not "another runner".
func TestUnwritableMigrationLock(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs Unix file modes, which root ignores")
	}
	url := newFile(t)
	a := newApp(t, url, migrate.Options{})
	must(t, a.run(t, func(ctx context.Context) error {
		o := migrate.Options{LockTimeout: 2 * time.Second, Migrations: []migrate.Migration{{
			Name: "2026_01_01_000000_one", Run: func(ctx context.Context) error { return nil },
		}}}
		_, err := migrate.Up(ctx, o)
		file := strings.TrimPrefix(url, "sqlite://") + "-migrate.lock"
		info, serr := os.Stat(file)
		must(t, err, serr)
		if m := info.Mode().Perm(); m != 0o600 {
			t.Errorf("lock file mode %o, want 600", m)
		}
		must(t, os.Chmod(file, 0o444))
		o.Migrations = append(o.Migrations, migrate.Migration{
			Name: "2026_01_02_000000_two", Run: func(ctx context.Context) error { return nil },
		})
		start := time.Now()
		_, err = migrate.Up(ctx, o)
		if err == nil || strings.Contains(err.Error(), "another runner") || time.Since(start) > time.Second {
			t.Errorf("after %v: %v", time.Since(start), err)
		}
		return nil
	}))
}

// Writes beside a read: Chunk closes each page first, so it works in memory.
func TestWriteWhileReading(t *testing.T) {
	a := newApp(t, sqlite.Memory+"?busy_timeout=200", migrate.Options{})
	must(t, a.run(t, func(ctx context.Context) error {
		must(t,
			schema.Create(ctx, "posts", func(b *schema.Blueprint) { b.ID(); b.Text("title") }),
			exec(ctx, `INSERT INTO posts (title) VALUES ('a'), ('b'), ('c')`),
		)
		for ps, err := range model.Query[Post]().OrderBy("id").Chunk(ctx, 2) {
			must(t, err)
			for _, p := range ps {
				if _, err := db.Exec(ctx, `UPDATE posts SET title = 'x' WHERE id = $1`, p.ID); err != nil {
					return err
				}
			}
		}
		return nil
	}))
}

// Only SQLite reads nested brackets as a quoted identifier.
func TestRawBracketsFailBeforeRunning(t *testing.T) {
	a := newApp(t, sqlite.Memory, migrate.Options{})
	must(t, a.run(t, func(ctx context.Context) error {
		must(t, schema.Create(ctx, "posts", func(b *schema.Blueprint) { b.ID(); b.Text("title") }))
		q := db.Table("posts").WhereRaw(db.Raw("tags[idx[1]] = 1"))
		if _, _, err := q.ToSQL(); err != nil {
			t.Errorf("ToSQL = %v", err)
		}
		var rows []Post
		_, derr := q.Delete(ctx)
		for _, err := range []error{q.Get(ctx, &rows), derr} {
			if !errors.Is(err, db.ErrInvalidQuery) || !strings.Contains(err.Error(), "on SQLite") {
				t.Errorf("on SQLite = %v", err)
			}
		}
		return nil
	}))
}

// Apps on separate in-memory databases migrate at the same time, while two
// runs on one database do not.
func TestMemoryLockPerDatabase(t *testing.T) {
	held, release := make(chan struct{}), make(chan struct{})
	first := newApp(t, sqlite.Memory, migrate.Options{})
	second := newApp(t, sqlite.Memory, migrate.Options{})
	// Outside a transaction, so that only the migration lock is held.
	hold := migrate.Migration{Name: "2026_01_02_000000_hold", NoTransaction: true, Run: func(context.Context) error {
		close(held)
		<-release
		return nil
	}}
	up := func(ms ...migrate.Migration) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := migrate.Up(ctx, migrate.Options{LockTimeout: 200 * time.Millisecond, Migrations: ms})
			return err
		}
	}
	must(t, first.run(t, up(createPosts)))
	done := make(chan error, 1)
	same := make(chan error, 1)
	go func() {
		done <- first.run(t, func(ctx context.Context) error {
			running := make(chan error, 1)
			go func() { running <- up(createPosts, hold)(ctx) }()
			<-held
			same <- up(createPosts, hold)(ctx)
			return <-running
		})
	}()
	if err := <-same; !errors.Is(err, migrate.ErrRefused) {
		t.Errorf("a second run on the same database = %v, want ErrRefused", err)
	}
	other := second.run(t, up(createPosts))
	close(release)
	must(t, other, <-done)
}

// Numeric columns refuse what PostgreSQL's types would.
func TestNumericColumns(t *testing.T) {
	a := newApp(t, sqlite.Memory, migrate.Options{})
	must(t, a.run(t, func(ctx context.Context) error {
		must(t, schema.Create(ctx, "n", func(b *schema.Blueprint) {
			b.ID()
			b.Integer("i").Nullable()
			b.BigInteger("b").Nullable()
			b.Float("f").Nullable()
		}))
		for _, c := range []struct {
			column string
			value  any
			ok     bool
		}{
			{"i", 1<<31 - 1, true}, {"i", -1 << 31, true}, {"i", nil, true}, {"i", "5", true},
			{"i", int64(1) << 31, false}, {"i", "abc", false}, {"i", 1.5, false},
			{"b", int64(math.MaxInt64), true}, {"b", nil, true}, {"b", "abc", false}, {"b", 1.5, false},
			{"f", 1.5, true}, {"f", 2, true}, {"f", nil, true}, {"f", "abc", false},
		} {
			err := db.Table("n").Insert(ctx, db.Values{c.column: c.value})
			if e, _ := errors.AsType[*db.Error](err); (err == nil) != c.ok || err != nil && e.SQLState != "23514" {
				t.Errorf("%s = %v (%T): %v", c.column, c.value, c.value, err)
			}
		}
		return nil
	}))
}

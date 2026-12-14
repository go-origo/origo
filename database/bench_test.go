package db_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
)

// BenchmarkExecution reads 100 posts through each level on the in-process
// driver, so it measures framework cost only, never network latency. Every
// case runs inside the same command, so Call overhead is shared.
func BenchmarkExecution(b *testing.B) {
	rows := make([][]driver.Value, 100)
	for i := range rows {
		rows[i] = postRow(int64(i+1), "title")
	}
	rec := &recorder{query: func(string, []driver.Value) ([]string, [][]driver.Value, error) {
		return postCols, rows, nil
	}}
	pool := sql.OpenDB(rec)
	b.Cleanup(func() { _ = pool.Close() })
	h := newHarness(b, rec, nil)
	const q = `SELECT "id", "user_id", "title", "published", "votes", "created_at", "updated_at" FROM "posts" WHERE "published" = $1 AND "votes" > $2 ORDER BY "id"`
	for _, tc := range []struct {
		name string
		run  func(ctx context.Context) error
	}{
		{"database_sql_manual", func(ctx context.Context) error {
			r, err := pool.QueryContext(ctx, q, true, int64(100))
			if err != nil {
				return err
			}
			defer r.Close()
			var out []Post
			for r.Next() {
				var p Post
				if err := r.Scan(&p.ID, &p.UserID, &p.Title, &p.Published, &p.Votes, &p.CreatedAt, &p.UpdatedAt); err != nil {
					return err
				}
				out = append(out, p)
			}
			benchSink = out
			return r.Err()
		}},
		{"raw_select", func(ctx context.Context) error {
			var out []Post
			return db.Select(ctx, &out, q, true, int64(100))
		}},
		{"table", func(ctx context.Context) error {
			var out []Post
			return db.Table("posts").Select("id", "user_id", "title", "published", "votes", "created_at", "updated_at").
				Where(db.Eq("published", true), db.GT("votes", 100)).OrderBy("id").Get(ctx, &out)
		}},
		{"model", func(ctx context.Context) error {
			_, err := model.Query[Post]().Where(db.Eq("published", true), db.GT("votes", 100)).OrderBy("id").Get(ctx)
			return err
		}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			err := h.run(func(ctx context.Context) error {
				for b.Loop() {
					if err := tc.run(ctx); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				b.Fatal(err)
			}
		})
	}
}

// benchSink keeps the manual baseline's result alive.
var benchSink []Post

package db_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
)

type ParamTag struct {
	ID   int64
	Name string
}

type ParamOwner struct {
	ID   int64
	Tags []ParamTag `model:"belongs_to_many"`
}

// TestBatchesStayUnderTheParameterLimit checks that FindMany, Attach and
// Detach split their keys under the session dialect's limit of bind
// parameters (32766 on SQLite, 65535 on PostgreSQL), and that a statement
// over it fails as an invalid query before it reaches the driver, whose own
// error would say nothing useful.
func TestBatchesStayUnderTheParameterLimit(t *testing.T) {
	for _, d := range []db.Dialect{db.Postgres, db.SQLite} {
		t.Run(d.String(), func(t *testing.T) {
			rec := &recorder{query: func(string, []driver.Value) ([]string, [][]driver.Value, error) {
				return []string{"id", "name"}, nil, nil
			}}
			h := newHarness(t, rec, func(c *db.Config) { c.Drivers[0].Dialect = d })
			limit := d.MaxParams()
			n := limit + 10
			ids := make([]int64, n)
			args := make([]any, limit+1)
			for i := range ids {
				ids[i] = int64(i + 1)
			}
			for i := range args {
				args[i] = i
			}
			err := h.run(func(ctx context.Context) error {
				if _, err := model.FindMany[ParamTag](ctx, ids...); err != nil {
					return fmt.Errorf("FindMany: %w", err)
				}
				o := ParamOwner{ID: 1}
				if err := model.Attach(ctx, &o, "tags", ids...); err != nil {
					return fmt.Errorf("Attach: %w", err)
				}
				if err := model.Detach(ctx, &o, "tags", ids...); err != nil {
					return fmt.Errorf("Detach: %w", err)
				}
				before := len(rec.statements())
				if _, err := db.Table("param_tags").Where(db.In("id", ids...)).Count(ctx); !errors.Is(err, db.ErrInvalidQuery) {
					t.Errorf("builder over the limit: %v", err)
				}
				if _, err := db.Exec(ctx, "SELECT 1", args...); !errors.Is(err, db.ErrInvalidQuery) || !strings.Contains(err.Error(), "bind parameters") {
					t.Errorf("raw SQL over the limit: %v", err)
				}
				if got := len(rec.statements()); got != before {
					t.Errorf("%d statements over the limit reached the driver", got-before)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			found, attached, detached := 0, 0, 0
			for i, sql := range rec.statements() {
				a := len(rec.args[i])
				if a > limit {
					t.Errorf("%d bind parameters in %.60s", a, sql)
				}
				switch {
				case strings.HasPrefix(sql, `SELECT`):
					found += a
				case strings.HasPrefix(sql, `INSERT`):
					attached += a
				case strings.HasPrefix(sql, `DELETE`):
					detached += a - 1 // the owner
				}
			}
			if found != n || attached != 2*n || detached != n {
				t.Errorf("keys sent: FindMany %d, Attach %d, Detach %d; want %d, %d, %d", found, attached/2, detached, n, n, n)
			}
		})
	}
}

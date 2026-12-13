package migrate_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/migrate"
)

// A4: a NoTransaction migration rejects deferred work and its context is
// invalid after it returns; a transactional migration's context is invalid
// after a panic too.
func TestMigrationContextsEnd(t *testing.T) {
	s := newSchema(t)
	var saved []context.Context
	var afterErr error
	ran := false
	plain := migrate.Migration{Name: "2026_02_01_000000_plain", NoTransaction: true, Run: func(ctx context.Context) error {
		saved = append(saved, ctx)
		afterErr = db.AfterCommit(ctx, func(context.Context) error { ran = true; return nil })
		_, err := db.Exec(ctx, "CREATE TABLE plain (id bigint)")
		return err
	}}
	panics := migrate.Migration{Name: "2026_02_02_000000_panics", Run: func(ctx context.Context) error {
		saved = append(saved, ctx)
		panic("boom")
	}}
	opts := migrate.Options{Migrations: []migrate.Migration{plain, panics}}
	a := newApp(t, s, opts)
	err := a.run(t, func(ctx context.Context) error {
		_, err := migrate.Up(ctx, opts)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "2026_02_02_000000_panics") {
		t.Fatalf("Up = %v", err)
	}
	if ran || !errors.Is(afterErr, db.ErrUnsupported) {
		t.Fatalf("AfterCommit in NoTransaction = %v, ran %v", afterErr, ran)
	}
	if len(saved) != 2 {
		t.Fatalf("saved %d contexts", len(saved))
	}
	for i, ctx := range saved {
		if _, err := db.Exec(ctx, "SELECT 1"); !errors.Is(err, db.ErrTransactionEnded) {
			t.Errorf("context %d after its migration returned: %v", i, err)
		}
	}
	if n := count(t, a, "SELECT count(*) FROM pg_tables WHERE schemaname = current_schema() AND tablename = 'plain'"); n != 1 {
		t.Fatal("the NoTransaction migration did not apply")
	}
}

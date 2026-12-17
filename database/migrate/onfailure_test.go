package migrate_test

import (
	"context"
	"testing"

	"github.com/go-origo/origo/database/migrate"
)

func TestOnFailureReportsSeed(t *testing.T) {
	var got []migrate.Failure
	opts := migrate.Options{OnFailure: func(_ context.Context, f migrate.Failure) { got = append(got, f) }}
	_, err := migrate.Seed(t.Context(), opts, "missing")
	if err == nil {
		t.Fatal("Seed succeeded")
	}
	if len(got) != 1 || got[0].Op != "db:seed" || got[0].Err != err {
		t.Fatalf("OnFailure got %+v", got)
	}
	if _, err := migrate.Up(t.Context(), migrate.Options{}); err != nil || len(got) != 1 {
		t.Fatalf("Up without migrations = %v, reports %d", err, len(got))
	}
}

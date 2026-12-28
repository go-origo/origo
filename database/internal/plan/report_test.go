package plan

import (
	"errors"
	"testing"
)

func TestReporterAllocatesNothingWhenNobodyListens(t *testing.T) {
	r := &Reporter{Dialect: Postgres, Connection: "default"}
	ctx, boom := t.Context(), errors.New("boom")
	if allocs := testing.AllocsPerRun(100, func() {
		got, running := r.Start(ctx, "SELECT 1")
		if got != ctx {
			t.Error("the context changed")
		}
		running.End(ctx, boom)
	}); allocs != 0 {
		t.Errorf("%v allocations, want 0", allocs)
	}
}

func TestKeyword(t *testing.T) {
	for query, want := range map[string]string{
		"SELECT 1":                     "SELECT",
		" \n(select 1) union select 2": "SELECT",
		"begin":                        "BEGIN",
		"VACUUM;":                      "VACUUM",
		"-- comment\nSELECT 1":         "",
		"":                             "",
	} {
		if got := keyword(query); got != want {
			t.Errorf("keyword(%q) = %q, want %q", query, got, want)
		}
	}
}

package dbtest

import (
	"strings"
	"testing"
)

func TestSQLiteFile(t *testing.T) {
	for _, tc := range []struct{ raw, suffix string }{
		{"sqlite://:memory:", ""},
		{"sqlite://:memory:?busy_timeout=10", ""},
		{"sqlite:///srv/app.db", "/test_x.db"},
		{"sqlite://data/app.db?busy_timeout=10", "/test_x.db?busy_timeout=10"},
	} {
		got := sqliteFile(t, tc.raw, "test_x")
		if tc.suffix == "" {
			if got != tc.raw {
				t.Errorf("sqliteFile(%q) = %q, want it unchanged", tc.raw, got)
			}
			continue
		}
		if !strings.HasPrefix(got, "sqlite:///") || !strings.HasSuffix(got, tc.suffix) || strings.Contains(got, "srv") || strings.Contains(got, "data/") {
			t.Errorf("sqliteFile(%q) = %q, want a file ending %q in a temporary directory", tc.raw, got, tc.suffix)
		}
	}
}

package db

import (
	"strings"
	"testing"
)

// TestRedactNeverPrintsCredentials covers passwords that url.Parse would
// split at an unescaped / or ?, reading user:digits as host:port.
func TestRedactNeverPrintsCredentials(t *testing.T) {
	for raw, want := range map[string]string{
		"postgres://user:hunter2@host:5432/app?sslmode=disable": "postgres://host:5432/app",
		"postgres://user:123/ss@host/db":                        "postgres://host/db",
		"postgres://user:123?pw@host/db":                        "postgres://host/db",
		"postgres://user:p@ss@word@host/db":                     "postgres://host/db",
		"postgres://user:secret#x@host/db":                      "postgres://host/db",
		"postgres://host/db":                                    "postgres://host/db",
	} {
		got := redact(raw)
		if got != want {
			t.Errorf("redact(%q) = %q, want %q", raw, got, want)
		}
		for _, secret := range []string{"hunter2", "123", "ss", "pw", "secret", "word", "user"} {
			if strings.Contains(raw, secret) && strings.Contains(got, secret) {
				t.Errorf("redact(%q) = %q keeps %q", raw, got, secret)
			}
		}
	}
}

func TestRedactAndWarnSQLite(t *testing.T) {
	for _, tc := range []struct{ raw, redacted, warning string }{
		{"sqlite:///srv/app.db", "sqlite:///srv/app.db", ""},
		{"sqlite://data/app.db?busy_timeout=1000#s3cret", "sqlite://data/app.db", ""},
		{"sqlite:///srv/a:b@c.db?key=s3cret", "sqlite:///srv/a:b@c.db", ""},
		{"sqlite://:memory:", "sqlite://:memory:", "DATABASE_URL is an in-memory SQLite database: its data is lost when the app stops"},
		{"sqlite://:memory:?busy_timeout=10", "sqlite://:memory:", "DATABASE_URL is an in-memory SQLite database: its data is lost when the app stops"},
		// The driver decodes the path before it compares it with :memory:.
		{"sqlite://%3Amemory%3A", "sqlite://%3Amemory%3A", "DATABASE_URL is an in-memory SQLite database: its data is lost when the app stops"},
		{"sqlite://%3amemory%3a?busy_timeout=10", "sqlite://%3amemory%3a", "DATABASE_URL is an in-memory SQLite database: its data is lost when the app stops"},
		{"sqlite://:memory%3A", "sqlite://:memory%3A", "DATABASE_URL is an in-memory SQLite database: its data is lost when the app stops"},
		{"sqlite://%3Amemory%3A.db", "sqlite://%3Amemory%3A.db", ""},
		{"postgres://u:p@host/db?sslmode=verify-full", "postgres://host/db", ""},
	} {
		if got := redact(tc.raw); got != tc.redacted || strings.Contains(got, "s3cret") {
			t.Errorf("redact(%q) = %q, want %q", tc.raw, got, tc.redacted)
		}
		if got := urlWarning("DATABASE_URL", tc.raw); got != tc.warning {
			t.Errorf("urlWarning(%q) = %q, want %q", tc.raw, got, tc.warning)
		}
	}
}

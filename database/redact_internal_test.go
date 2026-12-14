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

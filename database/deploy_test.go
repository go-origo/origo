package db

import (
	"strings"
	"testing"
)

func TestDeploy(t *testing.T) {
	for url, want := range map[string]string{
		"": "",
		"postgres://u:pw@h/db?sslmode=verify-full": "",
		"postgres://u:pw@h/db?sslmode=require":     "",
		"postgres://u:pw@h/db?sslmode=disable":     "sslmode=disable",
		"postgres://u:pw@h/db":                     "sslmode",
		"mysql://u:pw@h/db":                        "",
		"postgres://u:pw@h/db?sslmode=prefer":      "sslmode=prefer",
	} {
		got := strings.Join(deploy(Config{URL: url}), "\n")
		if want == "" && got != "" || !strings.Contains(got, want) || strings.Contains(got, "pw") {
			t.Errorf("deploy(%q) = %q, want %q", url, got, want)
		}
	}
}

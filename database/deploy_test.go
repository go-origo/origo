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

func TestDeployWithoutURL(t *testing.T) {
	models := make([]Model, 1)
	for name, c := range map[string]struct {
		cfg  Config
		want bool
	}{
		"no database":        {Config{}, false},
		"a driver":           {Config{Drivers: make([]Driver, 1)}, true},
		"models":             {Config{Models: models}, true},
		"a named connection": {Config{Models: models, Connections: map[string]string{"reports": "sqlite://r.db"}}, false},
		"a URL":              {Config{Models: models, URL: "sqlite://app.db"}, false},
	} {
		if got := strings.Contains(strings.Join(deploy(c.cfg), "\n"), "DATABASE_URL is not set"); got != c.want {
			t.Errorf("%s: warned = %v, want %v", name, got, c.want)
		}
	}
}

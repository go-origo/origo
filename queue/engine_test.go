package queue

import (
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/postgres"
	"github.com/go-origo/origo/database/sqlite"
)

// TestDriverPicked is about what an app says once it is built.
func TestDriverPicked(t *testing.T) {
	for _, c := range []struct{ driver, url, want string }{
		{"", "", "sync, without a database"},
		{"", "sqlite://:memory:", "database on SQLite, workers default=5"},
		{"", "postgres://127.0.0.1/app", "database on PostgreSQL, workers default=5"},
		{"database", "sqlite://:memory:", "database on SQLite, workers default=5"},
		{"sync", "sqlite://:memory:", "sync"},
		{"discard", "", "discard"},
	} {
		ch := New()
		env := map[string]string{"QUEUE_DRIVER": c.driver}
		if c.url != "" {
			env["DATABASE_URL"] = c.url
		}
		if _, err := origo.New(origo.Options[core.App]{
			Env: origo.NewEnv(env), Config: origo.Config{Channels: []core.Channel{ch}},
			Configure: func(cfg *origo.Config, _ *origo.Env) {
				if c.url != "" { // both, so that DATABASE_URL picks
					origo.Section[db.Config](cfg).Drivers = []db.Driver{sqlite.Driver, postgres.Driver}
				}
			},
		}); err != nil {
			t.Error(err)
		} else if got := describe(ch.st); got != c.want {
			t.Errorf("QUEUE_DRIVER=%q with %q: %q, want %q", c.driver, c.url, got, c.want)
		}
	}
}

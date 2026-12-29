package sqlite_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/sqlite"
)

// Importing the package adds its driver to Config.Drivers, and DATABASE_URL uses it.
func TestImportedDriver(t *testing.T) {
	const memory = "sqlite://:memory:"
	set := func(ds ...db.Driver) func(*db.Config) { return func(c *db.Config) { c.Drivers = ds } }
	for name, tc := range map[string]struct {
		url       string
		configure func(*db.Config)
		newErr    string
		dormant   bool
	}{
		"selected by the URL":     {memory, func(*db.Config) {}, "", false},
		"no URL":                  {"", func(*db.Config) {}, "", true},
		"appended too":            {memory, func(c *db.Config) { c.Drivers = append(c.Drivers, sqlite.Driver) }, "", false},
		"the app's list replaces": {memory, set(db.Driver{Name: "other", Schemes: []string{"other"}}), `no driver accepts the URL scheme "sqlite"`, false},
	} {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{}
			if tc.url != "" {
				env["DATABASE_URL"] = tc.url
			}
			var query *core.Command[core.NoInput, core.NoOutput]
			app, err := origo.New(origo.Options[core.App]{
				Env:       origo.NewEnv(env),
				Configure: func(cfg *origo.Config, _ *origo.Env) { tc.configure(origo.Section[db.Config](cfg)) },
				Register: func(a *core.App) {
					query = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
						_, err := db.Exec(ctx, "SELECT 1")
						return core.NoOutput{}, err
					})
				},
			})
			if tc.newErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.newErr) {
					t.Fatalf("New = %v, want %q", err, tc.newErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = app.Close(context.Background()) })
			if _, err := query.Call(t.Context(), core.NoInput{}); errors.Is(err, db.ErrNotConfigured) != tc.dormant || !tc.dormant && err != nil {
				t.Errorf("query = %v, want dormant = %v", err, tc.dormant)
			}
		})
	}
}

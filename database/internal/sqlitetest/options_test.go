package sqlitetest

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/model"
)

// Migrations and Seeders of the options are all an app needs to have the commands.
func TestMigrationsOfTheOptions(t *testing.T) {
	seed := migrate.Seeder{Name: "posts", Run: func(ctx context.Context) error {
		return model.Create(ctx, &Post{Title: "First"})
	}}
	for name, c := range map[string]struct {
		o    origo.Options[core.App]
		has  bool
		want string
	}{
		"not set":    {origo.Options[core.App]{}, false, ""},
		"empty list": {origo.Options[core.App]{Migrations: []migrate.Migration{}}, true, ""},
		"both":       {origo.Options[core.App]{Migrations: []migrate.Migration{createPosts}, Seeders: []migrate.Seeder{seed}}, true, createPosts.Name},
		"of Configure too": {origo.Options[core.App]{Migrations: []migrate.Migration{createPosts}, Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[migrate.Options](cfg).Seeders = []migrate.Seeder{seed}
		}}, true, createPosts.Name},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			o := c.o
			o.Channels = []core.Channel{cli.New(cli.Config{Out: &out, Err: &out, In: strings.NewReader("")})}
			o.Env = origo.NewEnv(map[string]string{"DATABASE_URL": newFile(t), "APP_ENV": "local"})
			app, err := origo.New(o)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = app.Close(context.Background()) })
			// "local" is disposable unless the app says otherwise.
			if err := app.Exec(context.Background(), "migrate:fresh", "--seed", "--yes"); (err == nil) != c.has || !strings.Contains(out.String(), c.want) {
				t.Fatalf("migrate:fresh: %v\n%s", err, out.String())
			}
		})
	}
}

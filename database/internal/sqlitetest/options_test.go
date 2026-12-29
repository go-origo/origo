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

// Migrations or Seeders in Configure are all an app needs to have the commands.
func TestMigrationsInConfigure(t *testing.T) {
	seed := migrate.Seeder{Name: "posts", Run: func(ctx context.Context) error {
		return model.Create(ctx, &Post{Title: "First"})
	}}
	for name, c := range map[string]struct {
		set  func(*migrate.Options)
		has  bool
		want string
	}{
		"not set":    {func(*migrate.Options) {}, false, ""},
		"empty list": {func(o *migrate.Options) { o.Migrations = []migrate.Migration{} }, true, ""},
		"both": {func(o *migrate.Options) {
			o.Migrations, o.Seeders = []migrate.Migration{createPosts}, []migrate.Seeder{seed}
		}, true, createPosts.Name},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			app, err := origo.New(origo.Options[core.App]{
				Channels:  []core.Channel{cli.New(cli.Config{Out: &out, Err: &out, In: strings.NewReader("")})},
				Env:       origo.NewEnv(map[string]string{"DATABASE_URL": newFile(t), "APP_ENV": "local"}),
				Configure: func(cfg *origo.Config, _ *origo.Env) { c.set(origo.Section[migrate.Options](cfg)) },
			})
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

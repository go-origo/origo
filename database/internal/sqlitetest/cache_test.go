package sqlitetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/cache/database"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/database/sqlite"
)

func TestDatabaseCacheIsUnsupported(t *testing.T) {
	var cmd *core.Command[core.NoInput, core.NoOutput]
	var calls map[string]func(context.Context) error
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"DATABASE_URL": sqlite.Memory, "CACHE_DRIVER": "database", "CACHE_URL": "cache"}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[db.Config](cfg).Drivers = []db.Driver{sqlite.Driver}
			origo.Section[cache.Config](cfg).Drivers = []cache.Driver{database.Driver}
		},
		Routes: func(app *core.App) {
			cmd = app.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				if err := schema.Create(ctx, "cache", database.Table); err != nil {
					return core.NoOutput{}, err
				}
				for name, call := range calls {
					if err := call(ctx); !errors.Is(err, db.ErrUnsupported) {
						t.Errorf("%s = %v, want db.ErrUnsupported", name, err)
					}
				}
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	calls = map[string]func(context.Context) error{
		"Put":       func(ctx context.Context) error { return cache.Put(ctx, "k", 1, time.Minute) },
		"Get":       func(ctx context.Context) error { _, _, err := cache.Get[int](ctx, "k"); return err },
		"Add":       func(ctx context.Context) error { _, err := cache.Add(ctx, "k", 1, time.Minute); return err },
		"Forget":    func(ctx context.Context) error { return cache.Forget(ctx, "k") },
		"Increment": func(ctx context.Context) error { _, err := cache.Increment(ctx, "n", 1, time.Minute); return err },
		"Prune":     func(ctx context.Context) error { _, err := database.Prune(ctx, "cache"); return err },
	}
	if _, err := cmd.Call(context.Background(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
}

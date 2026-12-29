package posts_test

import (
	"context"
	"errors"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/migrate"

	"github.com/go-origo/origo/examples/blogapp/app"
	"github.com/go-origo/origo/examples/blogapp/bootstrap"
	"github.com/go-origo/origo/examples/blogapp/database/migrations"
	"github.com/go-origo/origo/examples/blogapp/posts"
)

// TestPostCommands runs each command against the database of
// DATABASE_URL, in a schema of its own that the migrations create; without
// DATABASE_URL it is skipped.
func TestPostCommands(t *testing.T) {
	var (
		create *core.Command[posts.CreateInput, posts.Post]
		get    *core.Command[posts.GetInput, posts.Post]
		list   *core.Command[posts.ListInput, posts.Page]
		update *core.Command[posts.UpdateInput, posts.Post]
		del    *core.Command[posts.DeleteInput, core.NoOutput]
	)
	opts := bootstrap.Options()
	opts.Register = func(a *app.App) {
		create = a.Command(posts.Create)
		get = a.Command(posts.Get)
		list = a.Command(posts.List)
		update = a.Command(posts.Update)
		del = a.Command(posts.Delete)
	}
	opts, d := dbtest.Isolate(t, opts)
	a, err := origo.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close(context.WithoutCancel(t.Context())) })
	if err := d.Setup(func(ctx context.Context) error {
		_, err := migrate.Up(ctx, migrate.Options{Migrations: migrations.All})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	in := posts.CreateInput{
		Title: "Example",
	}
	created, err := create.Call(ctx, in)
	if err != nil || created.ID == 0 {
		t.Fatalf("Create = %+v, %v", created, err)
	}
	got, err := get.Call(ctx, posts.GetInput{ID: created.ID})
	if err != nil || got.ID != created.ID || got.Title != created.Title {
		t.Fatalf("Get = %+v, %v, want %+v", got, err, created)
	}
	page, err := list.Call(ctx, posts.ListInput{})
	if err != nil || page.Total != 1 || len(page.Data) != 1 || page.Data[0].ID != created.ID {
		t.Fatalf("List = %+v, %v", page, err)
	}
	updated, err := update.Call(ctx, posts.UpdateInput{ID: created.ID, Title: core.Some("Changed")})
	if err != nil || updated.Title != "Changed" {
		t.Fatalf("Update = %+v, %v", updated, err)
	}
	if _, err := del.Call(ctx, posts.DeleteInput{ID: created.ID}); err != nil {
		t.Fatalf("Delete = %v", err)
	}
	if _, err := get.Call(ctx, posts.GetInput{ID: created.ID}); !errors.As(err, new(posts.NotFound)) {
		t.Fatalf("Get after Delete = %v, want NotFound", err)
	}
}

package migrations

import (
	"context"

	"github.com/go-origo/origo/database/schema"
)

// createPostsTable creates the posts table.
func createPostsTable(ctx context.Context) error {
	return schema.Create(ctx, "posts", func(t *schema.Blueprint) {
		t.ID()
		t.String("title")
		t.Timestamps()
	})
}

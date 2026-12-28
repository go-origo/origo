// Package migrations lists the migrations of the app.
package migrations

import (
	"context"

	"github.com/go-origo/origo/auth/passkeys"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/schema"
)

// All lists the migrations in order.
var All = []migrate.Migration{
	{Name: "2026_12_22_100000_create_users_table", Run: func(ctx context.Context) error {
		return schema.Create(ctx, "users", func(t *schema.Blueprint) {
			t.ID()
			t.String("name")
			t.String("email").Unique()
			t.String("password")
			t.String("remember_token").Nullable()
			t.Timestamps()
		})
	}},
	{Name: "2026_12_28_100200_create_passkeys_table", Run: passkeys.CreateTable},
}

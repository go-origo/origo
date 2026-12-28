// Package migrations lists the migrations of the app.
package migrations

import (
	"context"

	"github.com/go-origo/origo/auth"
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
			t.Timestamp("email_verified_at").Nullable()
			t.String("password")
			t.String("remember_token").Nullable()
			t.String("api_token").Nullable().Unique()
			t.Timestamps()
		})
	}},
	{Name: "2026_12_22_100001_create_posts_table", Run: func(ctx context.Context) error {
		return schema.Create(ctx, "posts", func(t *schema.Blueprint) {
			t.ID()
			t.ForeignID("user_id")
			t.String("title")
			t.Boolean("draft")
			t.Timestamps()
		})
	}},
	{Name: "2026_12_28_100100_create_social_accounts_table", Run: func(ctx context.Context) error {
		return schema.Create(ctx, "social_accounts", func(t *schema.Blueprint) {
			t.ID()
			t.ForeignID("user_id")
			t.String("provider")
			t.String("provider_id")
			t.Timestamps()
			t.UniqueIndex("provider", "provider_id")
		})
	}},
	{Name: "2026_12_26_100000_create_password_reset_tokens_table", Run: auth.CreatePasswordResetTokensTable},
	{Name: "2027_01_05_090100_create_personal_access_tokens_table", Run: auth.CreateTokensTable},
}

// Package migrations lists the schema migrations of the app. origo
// make:migration writes a new one and prints the line to add to All.
package migrations

import "github.com/go-origo/origo/database/migrate"

// All is every migration, in any order: the time in each name orders them.
// Once a migration has run anywhere, keep its name and body unchanged.
var All = []migrate.Migration{
	{Name: "2026_12_15_141151_create_posts_table", Run: createPostsTable},
}

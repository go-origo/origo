// Package factories makes model records for tests and seeders.
package factories

import (
	"github.com/go-origo/origo/database/factory"

	"github.com/go-origo/origo/examples/blogapp/models"
)

// Post makes models.Post records for tests and seeders: fill
// its fields from f, such as f.Sentence(4) or f.Unique().Email().
var Post = factory.New(func(f *factory.Faker) models.Post {
	return models.Post{
		Title: f.Sentence(4),
	}
})

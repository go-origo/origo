// Package routes registers the commands of the app on its channels. Add each new
// command here: origo make:command prints the line.
package routes

import (
	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/examples/blogapp/app"
	"github.com/go-origo/origo/examples/blogapp/posts"
)

// Register registers every command of the app.
func Register(a *app.App) {
	a.HTTP("POST /posts").CLI("posts create").
		Doc(core.Doc{Summary: "Creates a post"}).
		Command(posts.Create)
	a.HTTP("GET /posts/{id}").CLI("posts get").
		Doc(core.Doc{Summary: "Returns a post"}).
		Command(posts.Get)
	a.HTTP("GET /posts").CLI("posts list").
		Doc(core.Doc{Summary: "Lists the posts"}).
		Command(posts.List)
	a.HTTP("PATCH /posts/{id}").CLI("posts update").
		Doc(core.Doc{Summary: "Updates a post"}).
		Command(posts.Update)
	a.HTTP("DELETE /posts/{id}").CLI("posts delete").
		Doc(core.Doc{Summary: "Deletes a post"}).
		Command(posts.Delete)
}

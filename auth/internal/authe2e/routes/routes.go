// Package routes registers the commands of the app.
package routes

import (
	"net/http"

	"github.com/go-origo/origo/auth/internal/authe2e/accounts"
	"github.com/go-origo/origo/auth/internal/authe2e/app"
	"github.com/go-origo/origo/auth/internal/authe2e/posts"
	"github.com/go-origo/origo/auth/internal/authe2e/users"
	"github.com/go-origo/origo/openapi"
)

// Register registers every command.
func Register(a *app.App) {
	guest := a.Public().Branch()
	guest.HTTP("POST /register").Command(users.Register)
	guest.HTTP("POST /login").WS("login").MCP("login").Command(users.Login)
	guest.HTTP("GET /auth/google").Command(accounts.Google)
	guest.HTTP("GET /auth/google/callback").Command(accounts.GoogleCallback)

	// The input of these commands takes the user, so they need nothing more.
	a.HTTP("GET /me").CLI("me").MCP("me").WS("me").Command(users.Me)
	a.HTTP("POST /posts").MCP("posts_create").Command(posts.Create)
	a.HTTP("GET /posts/{id}").MCP("posts_get").WS("posts.get").Command(posts.Get)

	member := a.WithAuth().Branch()
	member.HTTP("POST /logout").WS("logout").Command(users.Logout)
	member.HTTP("POST /logout-device").Command(users.LogoutDevice)
	member.HTTP("POST /logout-others").Command(users.LogoutOthers)
	member.HTTP("PUT /password").Command(users.UpdatePassword)
	member.HTTP("PATCH /posts/{id}").CLI("posts rename").MCP("posts_rename").WS("posts.rename").Command(posts.Rename)

	a.OnOpenAPI(document)
}

// document adds the 422 of a wrong password, which has the body of the 400.
func document(doc *openapi.Document) {
	for _, path := range []string{"/login", "/logout-others"} {
		responses := doc.Paths[path]["post"].Responses
		responses["422"] = &openapi.Response{
			Description: http.StatusText(http.StatusUnprocessableEntity), Content: responses["400"].Content,
		}
	}
}

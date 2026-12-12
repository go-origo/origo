package config

import (
	"cmp"
	"context"
	"crypto/subtle"
	"os"

	"github.com/go-origo/origo/examples/todoapp/auth"
)

// DEMO ONLY: two fixed accounts whose tokens default to "ada" and "root" for local runs.
// Set TODOAPP_USER_TOKEN and TODOAPP_ADMIN_TOKEN to secrets anywhere else; production
// code verifies real credentials (sessions, signed tokens) instead.
var demoUsers = []struct {
	env, fallback string
	user          auth.User
}{
	{"TODOAPP_USER_TOKEN", "ada", auth.User{Name: "ada"}},
	{"TODOAPP_ADMIN_TOKEN", "root", auth.User{Name: "root", Role: "admin"}},
}

// FindUser looks up the demo account whose token matches.
func FindUser(_ context.Context, token string) (auth.User, error) {
	for _, d := range demoUsers {
		want := cmp.Or(os.Getenv(d.env), d.fallback)
		if subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1 {
			return d.user, nil
		}
	}
	return auth.User{}, auth.InvalidToken{}
}

// Auth configures the auth extension.
func Auth() auth.Config { return auth.Config{FindUser: FindUser} }

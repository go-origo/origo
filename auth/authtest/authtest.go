// Package authtest helps to test apps that use origo/auth.
package authtest

import (
	"context"

	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/auth/internal/testhook"
	origotest "github.com/go-origo/origo/testing"
)

// Option changes ActingAs.
type Option struct {
	apply func(ctx context.Context, userID string) context.Context
}

// PasswordConfirmed lets the user through Auth.RequirePassword and auth.PasswordConfirmed,
// as if they had just called auth.ConfirmPassword:
//
//	c.HTTP("DELETE /account", authtest.ActingAs(t.Context(), &ana, authtest.PasswordConfirmed())).OK()
func PasswordConfirmed() Option {
	return Option{func(ctx context.Context, userID string) context.Context {
		return context.WithValue(ctx, testhook.PasswordConfirmed{}, userID)
	}}
}

// WithScopes limits the user to scopes, as a token with them would, for Auth.RequireScopes
// and auth.TokenCan. Without it the user has every scope:
//
//	c.HTTP("GET /orders", authtest.ActingAs(t.Context(), &ana, authtest.WithScopes("profile"))).Status(403)
//
// auth.CurrentToken is still nil: there is no token.
func WithScopes(scopes ...string) Option {
	return Option{func(ctx context.Context, userID string) context.Context {
		return context.WithValue(ctx, testhook.Scopes{}, testhook.Limit{User: userID, Scopes: scopes})
	}}
}

// ActingAs sends a request of an origotest.Client as user, or as a guest for nil,
// without a password and without running a request guard:
//
//	c.HTTP("GET /me", authtest.ActingAs(t.Context(), &ana)).OK()
func ActingAs[U auth.Authenticatable](ctx context.Context, user *U, opts ...Option) origotest.RequestOption {
	ctx = auth.WithUser(ctx, user)
	if user != nil {
		for _, o := range opts {
			ctx = o.apply(ctx, (*user).AuthIdentifier())
		}
	}
	return origotest.Context(ctx)
}

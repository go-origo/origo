// Package authtest helps to test apps that use origo/auth.
package authtest

import (
	"context"

	"github.com/go-origo/origo/auth"
	origotest "github.com/go-origo/origo/testing"
)

// ActingAs sends a request of an origotest.Client as user, or as a guest for nil,
// without a password and without running a request guard:
//
//	c.HTTP("GET /me", authtest.ActingAs(t.Context(), &ana)).OK()
func ActingAs[U auth.Authenticatable](ctx context.Context, user *U) origotest.RequestOption {
	return origotest.Context(auth.WithUser(ctx, user))
}

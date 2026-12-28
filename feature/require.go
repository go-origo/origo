package feature

import (
	"context"

	"github.com/go-origo/origo/core"
)

// Inactive is returned by Require: 400 on HTTP, feature_inactive.
type Inactive struct {
	core.Invalid[Inactive] `code:"feature_inactive" message:"This feature is not active."`
}

// Require returns middleware that lets a call through only when the feature is active, and
// answers the others with Inactive. scope returns who is asking, from the input of the
// middleware, which like any middleware input binds path fields, headers or resolvers:
//
//	type caller struct {
//		User *models.User `ext:"auth"`
//	}
//
//	func user(_ context.Context, in caller) (*models.User, error) { return in.User, nil }
//
//	a.With(feature.Require(features.NewCheckout, user)).HTTP("POST /checkout").Command(orders.Checkout)
//
// Its error fails the call.
func Require[S, V, In any](flag Flag[S, V], scope func(context.Context, In) (S, error)) func(context.Context, In, core.Next) core.Err[Inactive] {
	return func(ctx context.Context, in In, next core.Next) core.Err[Inactive] {
		who, err := scope(ctx, in)
		if err != nil {
			return err
		}
		active, err := flag.For(who).Active(ctx)
		if err != nil {
			return err
		}
		if !active {
			return Inactive{}
		}
		err = next(ctx)
		return err
	}
}

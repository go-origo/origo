// Package commit lets core defer work until the database transaction bound to a
// context commits, without core importing the database package. The database
// package binds a Binding; core's Dispatch checks for one.
package commit

import "context"

// Binding queues work until a transaction commits.
type Binding interface {
	// Defer queues fn to run once after the outermost commit, outside the
	// transaction, with a context derived from ctx, the caller's context.
	// It fails when the transaction has already ended, cannot defer work,
	// or belongs to another app than ctx.
	Defer(ctx context.Context, fn func(context.Context) error) error
}

type key struct{}

// With binds b to ctx. A nil b hides any binding of a parent context.
func With(ctx context.Context, b Binding) context.Context {
	return context.WithValue(ctx, key{}, b)
}

// From returns the binding of ctx, or nil, also for a nil ctx.
func From(ctx context.Context) Binding {
	if ctx == nil {
		return nil
	}
	b, _ := ctx.Value(key{}).(Binding)
	return b
}

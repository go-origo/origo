// Package testhook lets session/sessiontest put a session in a ctx without
// origo/session exporting a way to do it.
package testhook

import "context"

// Start is set by package session. It returns ctx with a session that holds values.
var Start func(ctx context.Context, values map[string]any) (context.Context, error)

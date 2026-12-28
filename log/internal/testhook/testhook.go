// Package testhook lets log/logtest reach the handler of an app without
// origo/log exporting a way to do it.
package testhook

import (
	"context"
	"log/slog"
)

// Handler is set by package log. It returns the handler of the app ctx belongs
// to, or nil when ctx belongs to none.
var Handler func(ctx context.Context) slog.Handler

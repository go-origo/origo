// Package observe tells the observers of an app, such as a tracing module, when
// an HTTP request, a command or a SQL statement starts and ends. origo collects
// them from Module.Observe, so each app has its own.
package observe

import (
	"context"
	"log/slog"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"time"
)

// Kinds of Op.
const (
	Command = "command"
	Request = "request"
	Query   = "query"
)

// Op is one operation of an app. Name and Attrs never hold input or bound SQL
// values.
type Op struct {
	// Kind is Command, Request or Query.
	Kind string
	// Name is the same for each run of the operation: the package and function
	// of a command, the method and route pattern of a request, or the first
	// keyword of a statement. It can differ in End: a request is then named
	// after the route that ran, which middleware can change by rewriting the path.
	Name string
	// Data is for observers that keep what they see inside the process. It may
	// hold input, so an exporter must not read it. A request sets its
	// *http.Request, to read a trace context from, and the other kinds nothing.
	Data any
	// Attrs are the attributes known at the start and, in End, also those of the
	// end.
	Attrs []slog.Attr
}

// Observer sees the operations of one app, from several goroutines at once. A
// panic in it is logged and never reaches the operation.
type Observer interface {
	// Start returns the context the operation runs with, derived from ctx.
	Start(ctx context.Context, op *Op) context.Context
	// End gets the context and the op of Start. err is the original error, which
	// can quote input.
	End(ctx context.Context, op *Op, took time.Duration, err error)
}

// Key is the app value under which origo stores the app's []Observer, in module
// order.
type Key struct{}

// From returns the observers of the app ctx belongs to, or nil. Package core sets
// it. Check it before building an Op, which costs nothing then in an app without
// observers.
var From = func(context.Context) []Observer { return nil }

// Start tells the observers of the app of ctx that op starts. Observers nest in
// module order: each gets the context of the one before. It returns the context
// to run op with and a function to call once when op ends.
func Start(ctx context.Context, op Op) (context.Context, func(err error, attrs ...slog.Attr)) {
	observers := From(ctx)
	if len(observers) == 0 {
		return ctx, func(error, ...slog.Attr) {}
	}
	return start(ctx, observers, op)
}

func start(ctx context.Context, observers []Observer, op Op) (context.Context, func(error, ...slog.Attr)) {
	type started struct {
		observer Observer
		ctx      context.Context
	}
	all := make([]started, 0, len(observers))
	renamed := new(atomic.Pointer[string])
	ctx = context.WithValue(ctx, renamedKey{}, renamed)
	for _, o := range observers {
		guard(ctx, &op, func() {
			ctx = o.Start(ctx, &op)
			all = append(all, started{o, ctx})
		})
	}
	began := time.Now()
	return ctx, func(err error, attrs ...slog.Attr) {
		took := time.Since(began)
		op.Attrs = slices.Concat(op.Attrs, attrs)
		if name := renamed.Load(); name != nil {
			op.Name = *name
		}
		for _, s := range slices.Backward(all) {
			guard(s.ctx, &op, func() { s.observer.End(s.ctx, &op, took, err) })
		}
	}
}

type renamedKey struct{}

// Rename sets the Name that the observers get in End for the innermost op of ctx.
func Rename(ctx context.Context, name string) {
	if renamed, ok := ctx.Value(renamedKey{}).(*atomic.Pointer[string]); ok {
		renamed.Store(&name)
	}
}

func guard(ctx context.Context, op *Op, f func()) {
	defer func() {
		if p := recover(); p != nil {
			slog.ErrorContext(ctx, "an observer panicked", "kind", op.Kind, "name", op.Name,
				slog.Group("panic", "value", p, "stack", string(debug.Stack())))
		}
	}()
	f()
}

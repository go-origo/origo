package core

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"runtime"
	"runtime/debug"

	"github.com/go-origo/origo/internal/channel"
)

// PanicError is a panic that origo recovered from a command, its middleware or a
// resolver. Clients see the internal error; the log, origo.Errors.Report and a direct
// Call get this one.
type PanicError struct {
	// Value is the argument of panic.
	Value any
	// Stack is the text of debug.Stack when the panic was recovered.
	Stack string

	pcs []uintptr
}

// Recovered returns the PanicError of a value that a first-party channel recovered. The
// deferred function that called recover must call it.
func Recovered(_ channel.Key, value any) *PanicError { return newPanicError(value) }

func newPanicError(value any) *PanicError {
	pcs := make([]uintptr, 64)
	pcs = pcs[:runtime.Callers(2, pcs)]
	// The frames before gopanic are those of the recovery, not of the panic.
	for i, pc := range pcs {
		if f := runtime.FuncForPC(pc - 1); f != nil && f.Name() == "runtime.gopanic" {
			pcs = pcs[i+1:]
			break
		}
	}
	return &PanicError{Value: value, Stack: string(debug.Stack()), pcs: pcs}
}

// Error returns "panic: " and the value, without the stack.
func (e *PanicError) Error() string { return fmt.Sprintf("panic: %v", e.Value) }

// Unwrap returns Value when it is an error, else nil.
func (e *PanicError) Unwrap() error {
	err, _ := e.Value.(error)
	return err
}

// StackTrace returns the program counters of the stack, starting where it panicked, for
// runtime.CallersFrames and for error trackers, which find it by its name.
func (e *PanicError) StackTrace() []uintptr { return e.pcs }

// Report is origo.Report: it reports an error that the app handled, unless clients cause
// errors of its category or the caller went away. When ctx does not belong to an app, it
// only logs err.
func Report(_ channel.Key, ctx context.Context, err error) {
	if err == nil || expected(err) || abandoned(ctx, err) {
		return
	}
	s := appOf(ctx)
	if s == nil {
		logFailure(ctx, "error reported with a ctx of no app: it is only logged", err)
		return
	}
	if rc := outermost(ctx); rc != nil {
		rc.markReported(err)
	}
	s.report(ctx, "error reported", err, true)
}

// ReportFailure reports the unexpected error of work that is not a command of its own, such
// as an MCP resource, HTTP middleware or an event listener. When ctx does not belong to an
// app, it only logs err.
func ReportFailure(_ channel.Key, ctx context.Context, msg string, err error, attrs ...any) {
	if s := appOf(ctx); s != nil {
		s.reportFailure(ctx, msg, err, attrs...)
		return
	}
	logFailure(ctx, msg, err, attrs...)
}

// ReportFailure reports an unexpected error of an invocation of the command through ch
// that core did not see, such as an output that can't be encoded, or that the channel
// took over with channel.Request.OnError. attrs are added to the log line.
func (c *Info) ReportFailure(_ channel.Key, ctx context.Context, ch, msg string, err error, attrs ...any) {
	if Current(ctx).Command != c {
		v, _ := c.viewPtr(ch)
		ctx = withRunContext(ctx, c, ch, channel.Request{}, v)
	}
	c.s.reportFailure(ctx, msg, err, attrs...)
}

// Outermost returns the invocation that a channel started, of which the one of ctx is
// itself or a nested Call.
func Outermost(_ channel.Key, ctx context.Context) Running {
	if rc := outermost(ctx); rc != nil {
		return *rc.running
	}
	return Running{}
}

func outermost(ctx context.Context) *runCtx {
	rc, _ := ctx.Value(runCtxKey{}).(*runCtx)
	if rc == nil || rc.Context == nil {
		return rc
	}
	return cmp.Or(outermost(rc.Context), rc) //nolint:contextcheck // the ctx the invocation came with
}

// reportFailure is report for the error an invocation ends with. The hooks do not get it
// again when the app passed the same value to Report before it returned it.
func (s *shared) reportFailure(ctx context.Context, msg string, err error, attrs ...any) {
	if abandoned(ctx, err) {
		return
	}
	rc := outermost(ctx)
	s.report(ctx, msg, err, rc == nil || !rc.wasReported(err), attrs...)
}

// reportingKey marks the ctx that the hooks get.
type reportingKey struct{}

// report logs err, then passes it to the hooks of the app if hooks is set. Every error that
// clients see as the internal one, on any channel, ends here once.
func (s *shared) report(ctx context.Context, msg string, err error, hooks bool, attrs ...any) {
	app, _ := s.values[channel.ReportersKey{}].(channel.Reporters)
	if ignored(ctx, app.Ignore, err) {
		return
	}
	logFailure(ctx, msg, err, attrs...)
	// An error of a hook is only logged: reporting it would call the hook again, without end.
	if !hooks || ctx.Value(reportingKey{}) != nil {
		return
	}
	ctx = context.WithValue(ctx, reportingKey{}, true)
	for _, hook := range app.Report {
		callHook(ctx, hook, err)
	}
}

func logFailure(ctx context.Context, msg string, err error, attrs ...any) {
	args := make([]any, 0, len(attrs)+8)
	if run := Current(ctx); run.Command != nil {
		args = append(args, "command", run.Command.String(), "channel", Outermost(channel.Key{}, ctx).Channel)
	}
	args = append(args, attrs...)
	if p, ok := errors.AsType[*PanicError](err); ok {
		args = append(args, slog.Group("panic", "value", p.Value, "stack", p.Stack))
	} else {
		args = append(args, "error", err)
	}
	logError(ctx, msg, args...)
}

// logError tags the entry with the request ID when there is one, so a client's
// generic internal error can be matched to the logged cause.
func logError(ctx context.Context, msg string, args ...any) {
	if id := channel.RequestID(ctx); id != "" {
		args = append(args, "request_id", id)
	}
	slog.ErrorContext(ctx, msg, args...)
}

func ignored(ctx context.Context, ignore func(error) bool, err error) bool {
	defer logHookPanic(ctx)
	return ignore != nil && ignore(err)
}

func callHook(ctx context.Context, hook func(context.Context, error), err error) {
	defer logHookPanic(ctx)
	hook(ctx, err)
}

func logHookPanic(ctx context.Context) {
	if p := recover(); p != nil {
		logError(ctx, "a hook that reports errors panicked", slog.Group("panic", "value", p, "stack", string(debug.Stack())))
	}
}

// expected reports whether err is an outcome that clients cause and see, such as a
// missing resource or an invalid input, rather than a fault of the server.
func expected(err error) bool {
	if _, ok := errors.AsType[*PanicError](err); ok {
		return false
	}
	switch category, _ := kindOf(err); category {
	case "", CategoryInternal, CategoryUnavailable, CategoryTimeout:
		return false
	}
	return true
}

// abandoned reports whether err only says that the caller went away or that the server
// stops: the ctx the outermost invocation came with was canceled. The jobs of cron and queue
// have no caller: when a shutdown cuts one off, nothing else tells that its work is not done.
func abandoned(ctx context.Context, err error) bool {
	caller := ctx //nolint:contextcheck // may be the ctx the invocation came with
	if rc := outermost(ctx); rc != nil {
		if ch := rc.running.Channel; ch == "cron" || ch == "queue" {
			return false
		}
		caller = rc.Context
	}
	return errors.Is(caller.Err(), context.Canceled) &&
		(errors.Is(err, context.Canceled) || errors.Is(err, context.Cause(caller)))
}

type reportedError struct {
	err  error
	next *reportedError
}

func (r *runCtx) markReported(err error) {
	e := &reportedError{err: err}
	for {
		e.next = r.reported.Load()
		if r.reported.CompareAndSwap(e.next, e) {
			return
		}
	}
}

// wasReported reports whether err itself was passed to Report during the invocation. An
// error that wraps the reported one, or that it wraps, may be another failure: both may
// hold a sentinel such as context.DeadlineExceeded.
func (r *runCtx) wasReported(err error) bool {
	for e := r.reported.Load(); e != nil; e = e.next {
		if reflect.ValueOf(err).Comparable() && err == e.err { //nolint:errorlint // errors.Is would match an error that wraps it
			return true
		}
	}
	return false
}

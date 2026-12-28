package origotest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo"
)

// reports holds the errors reported during one call.
type reports struct {
	mu   sync.Mutex
	errs []error
}

type reportsKey struct{}

func (r *reports) in(ctx context.Context) context.Context {
	return context.WithValue(ctx, reportsKey{}, r)
}

func (r *reports) all() []error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.errs)
}

// recordReports returns configure followed by a hook that keeps the errors each call
// reports before it passes them on.
func recordReports(configure func(*origo.Config, *origo.Env)) func(*origo.Config, *origo.Env) {
	return func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		next := cfg.Errors.Report
		cfg.Errors.Report = func(ctx context.Context, err error) {
			if r, ok := ctx.Value(reportsKey{}).(*reports); ok {
				r.mu.Lock()
				r.errs = append(r.errs, err)
				r.mu.Unlock()
			}
			if next != nil {
				next(ctx, err)
			}
		}
	}
}

// Reported asserts that the call reported an error that matches target, by errors.Is:
// the one the command failed with, or one passed to origo.Report.
//
//	c.HTTP("POST /import").Status(500).Reported(imports.ErrCorrupt)
func (r *Result) Reported(target error) *Result {
	r.t.Helper()
	reported := r.reports.all()
	if !slices.ContainsFunc(reported, func(err error) bool { return errors.Is(err, target) }) {
		r.t.Errorf("%s: the call reported %s, want %v among them", r.Channel, describeErrors(reported), target)
	}
	return r
}

// NothingReported asserts that the call reported no error, as after a declared failure
// or an invalid input.
func (r *Result) NothingReported() *Result {
	r.t.Helper()
	if reported := r.reports.all(); len(reported) > 0 {
		r.t.Errorf("%s: the call reported %s, want none", r.Channel, describeErrors(reported))
	}
	return r
}

// ReportedAs asserts that r reported an error of type T, by errors.AsType, and returns
// the first one:
//
//	p := origotest.ReportedAs[*core.PanicError](t, c.HTTP("GET /crash"))
func ReportedAs[T error](t testing.TB, r *Result) T {
	t.Helper()
	reported := r.reports.all()
	for _, err := range reported {
		if got, ok := errors.AsType[T](err); ok {
			return got
		}
	}
	t.Errorf("%s: the call reported %s, want a %v", r.Channel, describeErrors(reported), reflect.TypeFor[T]())
	var zero T
	return zero
}

func describeErrors(errs []error) string {
	if len(errs) == 0 {
		return "no errors"
	}
	out := make([]string, len(errs))
	for i, err := range errs {
		out[i] = fmt.Sprintf("%T %q", err, err)
	}
	return strings.Join(out, ", ")
}

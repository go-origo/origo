// Package observetest records the operations of an app, for the tests of the
// packages that report them.
package observetest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-origo/origo/internal/observe"
)

// Recorder is an observer that writes a line for each start and end, indented by
// how deep the operation is nested:
//
//	> request GET /orders/{id}
//	  > command orders.Show
//	  < command orders.Show channel=http
//	< request GET /orders/{id} status=200
type Recorder struct {
	mu    sync.Mutex
	lines []string
}

type depthKey struct{}

func depth(ctx context.Context) int {
	n, _ := ctx.Value(depthKey{}).(int)
	return n
}

// Start implements observe.Observer.
func (r *Recorder) Start(ctx context.Context, op *observe.Op) context.Context {
	n := depth(ctx)
	r.add(strings.Repeat("  ", n) + "> " + op.Kind + " " + op.Name)
	return context.WithValue(ctx, depthKey{}, n+1)
}

// End implements observe.Observer.
func (r *Recorder) End(ctx context.Context, op *observe.Op, took time.Duration, err error) {
	line := strings.Repeat("  ", depth(ctx)-1) + "< " + op.Kind + " " + op.Name
	for _, a := range op.Attrs {
		line += " " + a.String()
	}
	if err != nil {
		line += fmt.Sprintf(" error=%q", err)
	}
	if took < 0 {
		line += " took less than nothing"
	}
	r.add(line)
}

func (r *Recorder) add(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line)
}

// Take returns the lines since the last Take.
func (r *Recorder) Take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := slices.Clone(r.lines)
	r.lines = nil
	return out
}

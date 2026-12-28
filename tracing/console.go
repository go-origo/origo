package tracing

import (
	"cmp"
	"context"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/go-origo/origo/internal/term"
)

// console is a span processor that prints each trace as a tree once all its spans
// ended.
type console struct {
	w      io.Writer
	mu     sync.Mutex
	traces map[trace.TraceID]*tree
}

type tree struct {
	open  int
	ended []sdktrace.ReadOnlySpan
}

func newConsole(w io.Writer) *console {
	return &console{w: w, traces: map[trace.TraceID]*tree{}}
}

func (c *console) OnStart(_ context.Context, s sdktrace.ReadWriteSpan) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := s.SpanContext().TraceID()
	if c.traces[id] == nil {
		c.traces[id] = &tree{}
	}
	c.traces[id].open++
}

func (c *console) OnEnd(s sdktrace.ReadOnlySpan) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := s.SpanContext().TraceID()
	t := c.traces[id]
	t.ended = append(t.ended, s)
	t.open--
	if t.open == 0 {
		delete(c.traces, id)
		_, _ = io.WriteString(c.w, render(t.ended))
	}
}

func (*console) Shutdown(context.Context) error   { return nil }
func (*console) ForceFlush(context.Context) error { return nil }

// render draws the spans of a trace, children indented below their parent.
func render(spans []sdktrace.ReadOnlySpan) string {
	known := map[trace.SpanID]bool{}
	for _, s := range spans {
		known[s.SpanContext().SpanID()] = true
	}
	children := map[trace.SpanID][]sdktrace.ReadOnlySpan{}
	for _, s := range spans {
		parent := s.Parent().SpanID()
		if !known[parent] { // the trace of a caller
			parent = trace.SpanID{}
		}
		children[parent] = append(children[parent], s)
	}
	type line struct{ name, took, failure string }
	var lines []line
	nameWidth, tookWidth := 0, 0
	var walk func(parent trace.SpanID, indent string)
	walk = func(parent trace.SpanID, indent string) {
		slices.SortStableFunc(children[parent], func(a, b sdktrace.ReadOnlySpan) int {
			return cmp.Or(a.StartTime().Compare(b.StartTime()), a.EndTime().Compare(b.EndTime()))
		})
		for _, s := range children[parent] {
			l := line{name: indent + clean(s.Name()), took: duration(s.EndTime().Sub(s.StartTime()))}
			for _, a := range s.Attributes() {
				if a.Key == "http.response.status_code" {
					l.name += " " + a.Value.String()
				}
			}
			if st := s.Status(); st.Code == codes.Error {
				l.failure = "  failed: " + clean(st.Description)
			}
			nameWidth, tookWidth = max(nameWidth, term.VisibleLen(l.name)), max(tookWidth, len(l.took))
			lines = append(lines, l)
			walk(s.SpanContext().SpanID(), indent+"  ")
		}
	}
	walk(trace.SpanID{}, "")
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(term.PadRight(l.name, nameWidth) + "  " + strings.Repeat(" ", tookWidth-len(l.took)) + l.took + l.failure + "\n")
	}
	return b.String()
}

// clean keeps untrusted text from controlling the terminal and on one line.
func clean(s string) string {
	return term.Sanitize(strings.Join(strings.Fields(s), " "))
}

func duration(d time.Duration) string {
	return strconv.FormatFloat(float64(d.Microseconds())/1000, 'f', 1, 64) + "ms"
}

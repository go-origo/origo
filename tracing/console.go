package tracing

import (
	"context"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/go-origo/origo/internal/term"
)

// console is a span processor that prints a tree of spans when the first of them, such
// as the one of a request, ends. A span still open then is shown as not ended, and
// printed on its own if it ends later.
type console struct {
	w     io.Writer
	mu    sync.Mutex
	nodes map[trace.SpanID]*node // the spans not printed yet
}

type node struct {
	span     sdktrace.ReadOnlySpan
	ended    bool
	root     *node
	children []*node // in the order they started
}

func newConsole(w io.Writer) *console {
	return &console{w: w, nodes: map[trace.SpanID]*node{}}
}

func (c *console) OnStart(_ context.Context, s sdktrace.ReadWriteSpan) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := &node{span: s}
	n.root = n
	if parent := c.nodes[s.Parent().SpanID()]; parent != nil {
		n.root = parent.root
		parent.children = append(parent.children, n)
	}
	c.nodes[s.SpanContext().SpanID()] = n
}

func (c *console) OnEnd(s sdktrace.ReadOnlySpan) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.nodes[s.SpanContext().SpanID()]
	if n == nil { // its tree is printed
		n = &node{}
		n.root = n
	}
	n.span, n.ended = s, true
	if n.root == n {
		c.print(n)
	}
}

// Shutdown prints the trees whose first span never ended.
func (c *console) Shutdown(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, n := range c.nodes {
		if n.root == n {
			c.print(n)
		}
	}
	return nil
}

func (*console) ForceFlush(context.Context) error { return nil }

// print writes the tree of n and forgets it. The caller holds c.mu.
func (c *console) print(n *node) {
	type line struct{ name, took, failure string }
	var lines []line
	nameWidth, tookWidth := 0, 0
	var walk func(n *node, indent string)
	walk = func(n *node, indent string) {
		s := n.span
		delete(c.nodes, s.SpanContext().SpanID())
		l := line{name: indent + clean(s.Name()), took: "not ended"}
		if n.ended {
			l.took = duration(s.EndTime().Sub(s.StartTime()))
		}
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
		for _, child := range n.children {
			walk(child, indent+"  ")
		}
	}
	walk(n, "")
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(term.PadRight(l.name, nameWidth) + "  " + strings.Repeat(" ", tookWidth-len(l.took)) + l.took + l.failure + "\n")
	}
	_, _ = io.WriteString(c.w, b.String())
}

// clean keeps untrusted text from controlling the terminal and on one line.
func clean(s string) string {
	return term.Sanitize(strings.Join(strings.Fields(s), " "))
}

func duration(d time.Duration) string {
	return strconv.FormatFloat(float64(d.Microseconds())/1000, 'f', 1, 64) + "ms"
}

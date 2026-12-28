package observe

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
)

type tracked struct{}

// tracer adds its name to the context, as a tracer adds its span.
type tracer struct {
	name    string
	log     *[]string
	onStart func()
	onEnd   func()
}

func (o tracer) Start(ctx context.Context, op *Op) context.Context {
	if o.onStart != nil {
		o.onStart()
	}
	path, _ := ctx.Value(tracked{}).(string)
	*o.log = append(*o.log, "start "+path+">"+o.name+" "+op.Name)
	return context.WithValue(ctx, tracked{}, path+">"+o.name)
}

func (o tracer) End(ctx context.Context, op *Op, took time.Duration, err error) {
	line := "end " + ctx.Value(tracked{}).(string) + " " + op.Name + " " + err.Error()
	for _, a := range op.Attrs {
		line += " " + a.String()
	}
	*o.log = append(*o.log, line)
	if took < time.Millisecond {
		*o.log = append(*o.log, "took too little")
	}
	if o.onEnd != nil {
		o.onEnd()
	}
}

func withObservers(t *testing.T, observers ...Observer) {
	old := From
	From = func(context.Context) []Observer { return observers }
	t.Cleanup(func() { From = old })
}

func TestObserversNest(t *testing.T) {
	var log []string
	withObservers(t, tracer{name: "a", log: &log}, tracer{name: "b", log: &log})
	ctx, end := Start(t.Context(), Op{Kind: Query, Name: "SELECT", Attrs: []slog.Attr{slog.Int("n", 1)}})
	if got := ctx.Value(tracked{}); got != ">a>b" {
		t.Errorf("the operation runs with %v", got)
	}
	time.Sleep(time.Millisecond)
	end(errors.New("boom"), slog.Int("status", 500))
	want := []string{"start >a SELECT", "start >a>b SELECT", "end >a>b SELECT boom n=1 status=500", "end >a SELECT boom n=1 status=500"}
	if !slices.Equal(log, want) {
		t.Errorf("got %q, want %q", log, want)
	}
}

func TestRename(t *testing.T) {
	Rename(t.Context(), "no op")
	var log []string
	withObservers(t, tracer{name: "a", log: &log})
	outer, endOuter := Start(t.Context(), Op{Kind: Request, Name: "GET"})
	inner, endInner := Start(outer, Op{Kind: Command, Name: "orders.Show"})
	Rename(inner, "orders.List")
	Rename(outer, "GET /orders")
	time.Sleep(time.Millisecond)
	endInner(errors.New("boom"))
	endOuter(errors.New("boom"))
	want := []string{"start >a GET", "start >a>a orders.Show", "end >a>a orders.List boom", "end >a GET /orders boom"}
	if !slices.Equal(log, want) {
		t.Errorf("got %q, want %q", log, want)
	}
}

func TestPanickingObserverIsLogged(t *testing.T) {
	var out bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	var log []string
	bad := func() { panic("bad observer") }
	withObservers(t, tracer{name: "a", log: &log, onStart: bad}, tracer{name: "b", log: &log, onEnd: bad}, tracer{name: "c", log: &log})
	ctx, end := Start(t.Context(), Op{Kind: Query, Name: "SELECT"})
	if got := ctx.Value(tracked{}); got != ">b>c" {
		t.Errorf("the operation runs with %v", got)
	}
	time.Sleep(time.Millisecond)
	end(errors.New("boom"))
	// a never started, so it does not end.
	want := []string{"start >b SELECT", "start >b>c SELECT", "end >b>c SELECT boom", "end >b SELECT boom"}
	if !slices.Equal(log, want) {
		t.Errorf("got %q, want %q", log, want)
	}
	if got := strings.Count(out.String(), `msg="an observer panicked" kind=query name=SELECT panic.value="bad observer"`); got != 2 {
		t.Errorf("logged %d panics, want 2: %s", got, &out)
	}
}

func TestWithoutObservers(t *testing.T) {
	ctx := t.Context()
	allocs := testing.AllocsPerRun(100, func() {
		got, end := Start(ctx, Op{Kind: Query, Name: "SELECT"})
		if got != ctx {
			t.Error("the context changed")
		}
		end(nil)
	})
	if allocs != 0 {
		t.Errorf("%v allocations, want 0", allocs)
	}
}

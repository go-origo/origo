package check

import (
	"context"
	"fmt"
	"testing"
)

func TestDispatches(t *testing.T) {
	t.Parallel()
	dir := setupTempModule(t, map[string]string{
		"events/events.go": `package events

import (
	"context"

	"github.com/go-origo/origo/core"
)

type Payload struct{ ID int64 }

var (
	Completed = core.Event[Payload]("todos.completed")
	Moved     = core.KeyedEvent[Payload]("todos." + "moved")
	dynamic   = core.Event[Payload](name())
)

func name() string { return "x" }

func Fire(ctx context.Context) error { return dynamic.Dispatch(ctx, Payload{}) }
`,
		"todos/todos.go": `package todos

import (
	"context"

	"github.com/go-origo/origo/core"

	"example.com/testapp/events"
)

type Service struct{}

func (*Service) Complete(ctx context.Context) error {
	if err := events.Completed.Dispatch(ctx, events.Payload{ID: 1}); err != nil {
		return err
	}
	return events.Moved.Dispatch(ctx, "list-1", events.Payload{})
}

func Inline(ctx context.Context) error {
	return core.Event[events.Payload]("todos.inline").Dispatch(ctx, events.Payload{})
}

type fake struct{}

func (fake) Dispatch(context.Context, int) error { return nil }

func Other(ctx context.Context) error { return fake{}.Dispatch(ctx, 1) }
`,
	})
	got, err := Dispatches(context.Background(), dir, "./...")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`"" dynamic false events.Fire events/events.go:19`,
		`"todos.completed" events.Completed false todos.Service.Complete todos/todos.go:14`,
		`"todos.inline" core.Event[events.Payload]("todos.inline") false todos.Inline todos/todos.go:21`,
		`"todos.moved" events.Moved true todos.Service.Complete todos/todos.go:17`,
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i, d := range got {
		if s := fmt.Sprintf("%q %s %v %s %s:%d", d.Event, d.Expr, d.Keyed, d.Func, d.File, d.Line); s != want[i] {
			t.Errorf("got  %s\nwant %s", s, want[i])
		}
	}
}

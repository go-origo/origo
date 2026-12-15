package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/go-origo/origo/internal/check"
	"github.com/go-origo/origo/internal/manifest"
)

func TestMergeEvents(t *testing.T) {
	m := &manifest.Manifest{
		Commands: []*manifest.Command{{ID: "example.com/app/todos.Notify", Func: "example.com/app/todos.Notify"}},
		Events: []*manifest.Event{
			{Name: "todos.completed", Keyed: true, Listeners: []string{"example.com/app/todos.Notify"}},
			{Name: "todos.idle"},
		},
	}
	ds := []check.Dispatch{
		{Event: "todos.completed", Expr: "Completed", Keyed: true, Func: "todos.Complete", File: "todos/complete.go", Line: 11},
		{Event: "todos.orphan", Expr: "Orphan", Func: "todos.Sweep", File: "todos/sweep.go", Line: 4},
		{Expr: "dynamic", Func: "events.Fire", File: "events/events.go", Line: 9},
	}
	rows, unnamed := mergeEvents(m, ds)
	if len(rows) != 3 || len(unnamed) != 1 || rows[0].Listeners[0] != "todos.Notify" || len(rows[1].Dispatches) != 0 || rows[2].Name != "todos.orphan" {
		t.Fatalf("rows %+v, unnamed %+v", rows, unnamed)
	}
	var b bytes.Buffer
	writeEventRows(&b, rows, unnamed)
	for _, want := range []string{
		"todos.completed  yes    -          todos.Notify  todos.Complete todos/complete.go:11\n",
		"todos.idle       no     -          -             - (never dispatched in these packages)\n",
		"todos.orphan     no     -          -             todos.Sweep todos/sweep.go:4\n",
		"Dispatches whose event name is not a constant:\n  dynamic in events.Fire events/events.go:9\n",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q in:\n%s", want, b.String())
		}
	}
	b.Reset()
	writeEventRows(&b, nil, nil)
	if b.String() != "no events\n" {
		t.Errorf("empty = %q", b.String())
	}
}

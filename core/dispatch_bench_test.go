package core_test

import (
	"testing"

	"github.com/go-origo/origo/core"
)

type benchEvent struct {
	ID int64 `json:"id"`
}

var benchCreated = core.Event[benchEvent]("bench.created")

// BenchmarkDispatch measures Dispatch with one broadcast and no listener,
// the path the database commit check sits on.
func BenchmarkDispatch(b *testing.B) {
	events, err := core.NewEvents(core.NewMemoryBroker(), benchCreated)
	if err != nil {
		b.Fatal(err)
	}
	ctx := core.WithEvents(b.Context(), events)
	b.ReportAllocs()
	for b.Loop() {
		if err := benchCreated.Dispatch(ctx, benchEvent{ID: 1}); err != nil {
			b.Fatal(err)
		}
	}
}

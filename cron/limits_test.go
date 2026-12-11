package cron

import (
	"context"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

func TestJobCapacity(t *testing.T) {
	for _, limit := range []int{1, 16} {
		s := New(Config{Overlap: limit > 1})
		var j job
		for i := range limit {
			if !s.acquire(&j) {
				t.Fatalf("run %d refused before reaching limit %d", i+1, limit)
			}
		}
		if s.acquire(&j) {
			t.Fatalf("accepted a run above limit %d", limit)
		}
		j.running.Add(-1)
		if !s.acquire(&j) {
			t.Fatal("refused a run after capacity was released")
		}
	}
}

func TestAttachRejectsSubMillisecondInterval(t *testing.T) {
	app := core.New(channel.Key{}, core.App{}, New(Config{}))
	app.Cron("@every 1µs").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	})
	if err := app.Build(); err == nil || !strings.Contains(err.Error(), "cron interval must be at least 1ms") {
		t.Fatalf("Build() = %v, want minimum interval error", err)
	}
}

package cron

import (
	"context"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
)

func TestJobCapacity(t *testing.T) {
	for _, limit := range []int{1, 16} {
		j := &job{overlap: limit > 1}
		for i := range limit {
			if !j.acquire() {
				t.Fatalf("run %d refused before reaching limit %d", i+1, limit)
			}
		}
		if j.acquire() {
			t.Fatalf("accepted a run above limit %d", limit)
		}
		j.running.Add(-1)
		if !j.acquire() {
			t.Fatal("refused a run after capacity was released")
		}
	}
}

func TestAttachRejectsSubMillisecondInterval(t *testing.T) {
	app := boot.New(core.App{}, New(Config{}))
	app.Cron("@every 1µs").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	})
	if err := app.Build(); err == nil || !strings.Contains(err.Error(), "cron interval must be at least 1ms") {
		t.Fatalf("Build() = %v, want minimum interval error", err)
	}
}

func TestAttachRejectsStream(t *testing.T) {
	app := boot.New(core.App{}, New(Config{}))
	app.Cron("@every 1m").Stream(func(context.Context, core.NoInput, *core.Stream[int]) core.NoErrors { return nil })
	if err := app.Build(); err == nil || !strings.Contains(err.Error(), "cron can't run a stream command") {
		t.Fatalf("Build() = %v, want stream rejection", err)
	}
}

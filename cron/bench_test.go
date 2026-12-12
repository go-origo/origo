package cron_test

import (
	"testing"
	"time"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/internal/boot"
)

func BenchmarkScheduleNext(b *testing.B) {
	benchmarkScheduleNext(b, "15 8 * * MON-FRI")
}

func BenchmarkScheduleNextEveryMinute(b *testing.B) {
	benchmarkScheduleNext(b, "* * * * *")
}

func benchmarkScheduleNext(b *testing.B, spec string) {
	sched, err := cron.ParseSchedule(spec)
	if err != nil {
		b.Fatal(err)
	}
	next := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	b.ReportAllocs()
	for b.Loop() {
		next = sched.Next(next)
		if next.IsZero() {
			b.Fatal("schedule has no next event")
		}
	}
}

func BenchmarkTrigger(b *testing.B) {
	app := boot.New(core.App{}, cron.New(cron.Config{}))
	cmd := app.Cron("@daily").Command(emptyCmd)
	if err := app.Build(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := cron.Trigger(b.Context(), app, cmd.Info()); err != nil {
			b.Fatal(err)
		}
	}
}

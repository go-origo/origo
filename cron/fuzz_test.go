package cron_test

import (
	"testing"
	"time"

	"github.com/go-origo/origo/cron"
)

func FuzzParseSchedule(f *testing.F) {
	for _, seed := range []string{
		"* * * * *", "*/15 9-17 * * mon-fri", "0 0 29 2 *", "0 0 31 4 *",
		"@daily", "@every 90s", "1-59/9223372036854775807 * * * *", "1-5/2,7 0 1 1 0,7",
	} {
		f.Add(seed)
	}
	from := time.Date(2026, 3, 8, 1, 59, 30, 0, time.UTC)
	f.Fuzz(func(t *testing.T, spec string) {
		sched, err := cron.ParseSchedule(spec)
		if err != nil {
			return
		}
		// Next must terminate and move strictly forward (or report "never").
		if next := sched.Next(from); !next.IsZero() && !next.After(from) {
			t.Fatalf("Next(%v) = %v for %q, want a later time", from, next, spec)
		}
	})
}

package cron_test

import (
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/cron"
)

func TestParseScheduleAndNext(t *testing.T) {
	utc := time.UTC

	tests := []struct {
		name  string
		spec  string
		after time.Time
		want  time.Time
	}{
		{
			name:  "every minute truncates seconds",
			spec:  "* * * * *",
			after: time.Date(2026, 4, 10, 12, 34, 45, 500, utc),
			want:  time.Date(2026, 4, 10, 12, 35, 0, 0, utc),
		},
		{
			name:  "exact minute advances strictly",
			spec:  "* * * * *",
			after: time.Date(2026, 4, 10, 12, 34, 0, 0, utc),
			want:  time.Date(2026, 4, 10, 12, 35, 0, 0, utc),
		},
		{
			name:  "steps and lists",
			spec:  "0,15,30,45 9-17/2 * * *",
			after: time.Date(2026, 4, 10, 10, 50, 0, 0, utc),
			want:  time.Date(2026, 4, 10, 11, 0, 0, 0, utc),
		},
		{
			name:  "range with step inside same hour",
			spec:  "10-20/3 * * * *",
			after: time.Date(2026, 4, 10, 8, 13, 0, 0, utc),
			want:  time.Date(2026, 4, 10, 8, 16, 0, 0, utc),
		},
		{
			name:  "sunday as 0",
			spec:  "30 6 * * 0",
			after: time.Date(2026, 4, 11, 12, 0, 0, 0, utc), // Saturday
			want:  time.Date(2026, 4, 12, 6, 30, 0, 0, utc), // Sunday
		},
		{
			name:  "sunday as 7",
			spec:  "30 6 * * 7",
			after: time.Date(2026, 4, 11, 12, 0, 0, 0, utc), // Saturday
			want:  time.Date(2026, 4, 12, 6, 30, 0, 0, utc), // Sunday
		},
		{
			name:  "dow range ending at 7 wraps sunday",
			spec:  "0 8 * * 5-7",
			after: time.Date(2026, 4, 11, 9, 0, 0, 0, utc), // Saturday after 08:00
			want:  time.Date(2026, 4, 12, 8, 0, 0, 0, utc), // Sunday
		},
		{
			name:  "month and weekday names case insensitive",
			spec:  "0 9 * JAN,mar MON-FRI",
			after: time.Date(2026, 1, 30, 10, 0, 0, 0, utc), // Friday Jan 30
			want:  time.Date(2026, 3, 2, 9, 0, 0, 0, utc),   // Monday Mar 2
		},
		{
			name:  "year rollover",
			spec:  "0 0 1 1 *",
			after: time.Date(2026, 12, 31, 23, 59, 0, 0, utc),
			want:  time.Date(2027, 1, 1, 0, 0, 0, 0, utc),
		},
		{
			name:  "leap day feb 29 from non-leap year",
			spec:  "15 4 29 2 *",
			after: time.Date(2025, 3, 1, 0, 0, 0, 0, utc),
			want:  time.Date(2028, 2, 29, 4, 15, 0, 0, utc),
		},
		{
			name:  "leap day feb 29 across non-leap century 2100",
			spec:  "0 0 29 2 *",
			after: time.Date(2096, 3, 1, 0, 0, 0, 0, utc),
			want:  time.Date(2104, 2, 29, 0, 0, 0, 0, utc),
		},
		{
			name:  "dom and dow both restricted match either (OR)",
			spec:  "0 0 15 * 1",
			after: time.Date(2026, 4, 12, 0, 0, 0, 0, utc), // Sunday Apr 12
			want:  time.Date(2026, 4, 13, 0, 0, 0, 0, utc), // Monday Apr 13
		},
		{
			name:  "dom and dow both restricted match either (OR) hitting dom first",
			spec:  "0 0 15 * 1",
			after: time.Date(2026, 4, 14, 0, 0, 0, 0, utc), // Tuesday Apr 14
			want:  time.Date(2026, 4, 15, 0, 0, 0, 0, utc), // Wednesday Apr 15
		},
		{
			name:  "dom wildcard and dow restricted match only dow (AND)",
			spec:  "0 0 * * 1",
			after: time.Date(2026, 4, 14, 0, 0, 0, 0, utc), // Tuesday Apr 14
			want:  time.Date(2026, 4, 20, 0, 0, 0, 0, utc), // Monday Apr 20
		},
		{
			name:  "dom restricted and dow wildcard match only dom (AND)",
			spec:  "0 0 15 * *",
			after: time.Date(2026, 4, 12, 0, 0, 0, 0, utc),
			want:  time.Date(2026, 4, 15, 0, 0, 0, 0, utc),
		},
		{
			name:  "descriptor @hourly",
			spec:  "@hourly",
			after: time.Date(2026, 4, 10, 12, 15, 0, 0, utc),
			want:  time.Date(2026, 4, 10, 13, 0, 0, 0, utc),
		},
		{
			name:  "descriptor @daily",
			spec:  "@daily",
			after: time.Date(2026, 4, 10, 0, 0, 0, 0, utc),
			want:  time.Date(2026, 4, 11, 0, 0, 0, 0, utc),
		},
		{
			name:  "descriptor @midnight",
			spec:  "@midnight",
			after: time.Date(2026, 4, 10, 23, 59, 0, 0, utc),
			want:  time.Date(2026, 4, 11, 0, 0, 0, 0, utc),
		},
		{
			name:  "descriptor @weekly",
			spec:  "@weekly",
			after: time.Date(2026, 4, 10, 12, 0, 0, 0, utc), // Friday
			want:  time.Date(2026, 4, 12, 0, 0, 0, 0, utc),  // Sunday
		},
		{
			name:  "descriptor @monthly",
			spec:  "@monthly",
			after: time.Date(2026, 4, 10, 12, 0, 0, 0, utc),
			want:  time.Date(2026, 5, 1, 0, 0, 0, 0, utc),
		},
		{
			name:  "descriptor @yearly",
			spec:  "@yearly",
			after: time.Date(2026, 1, 1, 0, 0, 0, 0, utc),
			want:  time.Date(2027, 1, 1, 0, 0, 0, 0, utc),
		},
		{
			name:  "descriptor @annually",
			spec:  "@annually",
			after: time.Date(2026, 6, 1, 0, 0, 0, 0, utc),
			want:  time.Date(2027, 1, 1, 0, 0, 0, 0, utc),
		},
		{
			name:  "descriptor @every",
			spec:  "@every 90s",
			after: time.Date(2026, 4, 10, 12, 0, 10, 0, utc),
			want:  time.Date(2026, 4, 10, 12, 1, 40, 0, utc),
		},
		{
			name:  "impossible feb 30 returns zero time",
			spec:  "0 0 30 2 *",
			after: time.Date(2026, 1, 1, 0, 0, 0, 0, utc),
			want:  time.Time{},
		},
		{
			name:  "impossible apr 31 returns zero time",
			spec:  "0 0 31 4 *",
			after: time.Date(2026, 1, 1, 0, 0, 0, 0, utc),
			want:  time.Time{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sched, err := cron.ParseSchedule(tc.spec)
			if err != nil {
				t.Fatalf("ParseSchedule(%q) error = %v", tc.spec, err)
			}
			got := sched.Next(tc.after)
			if !got.Equal(tc.want) {
				t.Fatalf("Next(%v) = %v, want %v", tc.after, got, tc.want)
			}
		})
	}
}

func TestScheduleDST(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}

	t.Run("spring forward skips nonexistent 02:30", func(t *testing.T) {
		sched, err := cron.ParseSchedule("30 2 * * *")
		if err != nil {
			t.Fatal(err)
		}
		after := time.Date(2026, 3, 8, 1, 0, 0, 0, ny) // 02:00 EST -> 03:00 EDT
		got := sched.Next(after)
		want := time.Date(2026, 3, 9, 2, 30, 0, 0, ny)
		if !got.Equal(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("spring forward every minute jumps 01:59 EST to 03:00 EDT", func(t *testing.T) {
		sched, err := cron.ParseSchedule("* * * * *")
		if err != nil {
			t.Fatal(err)
		}
		after := time.Date(2026, 3, 8, 1, 59, 0, 0, ny)
		got := sched.Next(after)
		want := time.Date(2026, 3, 8, 3, 0, 0, 0, ny)
		if !got.Equal(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("fall back hourly fires every 60 elapsed minutes", func(t *testing.T) {
		sched, err := cron.ParseSchedule("@hourly")
		if err != nil {
			t.Fatal(err)
		}
		t0 := time.Date(2026, 11, 1, 0, 30, 0, 0, ny) // EDT
		t1 := sched.Next(t0)                          // 01:00 EDT
		t2 := sched.Next(t1)                          // 01:00 EST (1h later)
		t3 := sched.Next(t2)                          // 02:00 EST (1h later)
		if t1.Sub(t0) != 30*time.Minute || t2.Sub(t1) != time.Hour || t3.Sub(t2) != time.Hour {
			t.Fatalf("unexpected fall-back steps: t0=%v t1=%v t2=%v t3=%v", t0, t1, t2, t3)
		}
	})

	t.Run("midnight spring forward does not skip 01:00", func(t *testing.T) {
		sp, err := time.LoadLocation("America/Sao_Paulo")
		if err != nil {
			t.Fatalf("LoadLocation: %v", err)
		}
		sched, err := cron.ParseSchedule("0 1 4 11 *")
		if err != nil {
			t.Fatal(err)
		}
		after := time.Date(2018, 11, 2, 12, 0, 0, 0, sp)
		got := sched.Next(after)
		want := time.Date(2018, 11, 4, 1, 0, 0, 0, sp)
		if !got.Equal(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("historical offset change between minutes", func(t *testing.T) {
		loc, err := time.LoadLocation("Africa/Monrovia")
		if err != nil {
			t.Fatal(err)
		}
		sched, err := cron.ParseSchedule("45 0 * * *")
		if err != nil {
			t.Fatal(err)
		}
		// The clock jumped from 23:59:59 to 00:44:30.
		after := time.Date(1972, 1, 6, 23, 30, 0, 0, loc)
		want := time.Date(1972, 1, 7, 0, 45, 0, 0, loc)
		if got := sched.Next(after); !got.Equal(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("nil schedule is safe", func(t *testing.T) {
		var nilSched *cron.Schedule
		if !nilSched.Next(time.Now()).IsZero() || nilSched.String() != "" {
			t.Fatal("nil schedule should return zero time and empty string")
		}
		sched, err := cron.ParseSchedule("@daily")
		if err != nil || sched.String() != "@daily" {
			t.Fatalf("String() = %q, %v", sched.String(), err)
		}
	})
}

func TestParseScheduleInvalid(t *testing.T) {
	bad := []string{
		"",
		"   ",
		"* * * *",
		"* * * * * *",
		"@unknown",
		"@hourly extra",
		"@every",
		"@every 0s",
		"@every -5m",
		"@every 1m extra",
		"@every nope",
		"*/0 * * * *",
		"*/-2 * * * *",
		"1-5/0 * * * *",
		"5/10 * * * *",
		"60 * * * *",
		"* 24 * * *",
		"* * 0 * *",
		"* * 32 * *",
		"* * * 0 *",
		"* * * 13 *",
		"* * * * 8",
		"10-5 * * * *",
		"1,,2 * * * *",
		",1 * * * *",
		"1, * * * *",
		"1-2-3 * * * *",
		"*/2/3 * * * *",
		"-5 * * * *",
		"5- * * * *",
		"+1 * * * *",
		"* * * foo *",
		"* * * * funday",
		"9999999999999999999999999 * * * *",
		"*/9999999999999999999999999 * * * *",
	}
	for _, spec := range bad {
		if _, err := cron.ParseSchedule(spec); err == nil {
			t.Errorf("ParseSchedule(%q) succeeded, want error", spec)
		}
	}
}

func TestParseScheduleHugeStep(t *testing.T) {
	// Starting at 1, v += MaxInt would wrap negative and shift by a negative count.
	spec := "1-59/" + strconv.Itoa(math.MaxInt) + " * * * *"
	sched, err := cron.ParseSchedule(spec)
	if err != nil {
		t.Fatalf("ParseSchedule(%q) = %v", spec, err)
	}
	from := time.Date(2026, 1, 1, 10, 30, 0, 0, time.UTC)
	if got, want := sched.Next(from), time.Date(2026, 1, 1, 11, 1, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("Next = %v, want %v", got, want)
	}
}

func TestNextStripsMonotonicClock(t *testing.T) {
	sched, err := cron.ParseSchedule("* * * * *")
	if err != nil {
		t.Fatal(err)
	}
	next := sched.Next(time.Now())
	if strings.Contains(next.String(), "m=") {
		t.Fatalf("Next kept the monotonic reading: %s", next)
	}
}

func TestNextMatchesMinuteScan(t *testing.T) {
	for _, tc := range []struct {
		zone  string
		year  int
		month time.Month
		day   int
	}{
		{"America/New_York", 2026, time.March, 8},
		{"America/New_York", 2026, time.November, 1},
		{"Australia/Lord_Howe", 2026, time.April, 5},
		{"Australia/Lord_Howe", 2026, time.October, 4},
		{"Pacific/Apia", 2011, time.December, 29},
	} {
		loc, err := time.LoadLocation(tc.zone)
		if err != nil {
			t.Fatal(err)
		}
		sched, err := cron.ParseSchedule("5,45 1,2,8,23 * * *")
		if err != nil {
			t.Fatal(err)
		}
		start := time.Date(tc.year, tc.month, tc.day, 0, 0, 0, 0, loc)
		for after := start; after.Before(start.Add(48 * time.Hour)); after = after.Add(17 * time.Minute) {
			want := after.Add(time.Minute)
			for {
				h, m, _ := want.Clock()
				if (h == 1 || h == 2 || h == 8 || h == 23) && (m == 5 || m == 45) {
					break
				}
				want = want.Add(time.Minute)
			}
			if got := sched.Next(after); !got.Equal(want) {
				t.Fatalf("%s Next(%v) = %v, minute scan found %v", tc.zone, after, got, want)
			}
		}
	}
}

package cron_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/origo-go/origo/core"
	"github.com/origo-go/origo/cron"
	"github.com/origo-go/origo/internal/channel"
	"github.com/origo-go/origo/web"
)

func emptyCmd(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func requireErrContains(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", substr)
	}
	if !strings.Contains(err.Error(), substr) {
		t.Fatalf("error %q does not contain %q", err.Error(), substr)
	}
}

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

func TestAttachFailClosed(t *testing.T) {
	t.Run("invalid schedule fails with source location", func(t *testing.T) {
		app := core.New(core.App{}, cron.New(cron.Config{}))
		app.Cron("bad-spec").Command(emptyCmd)
		err := app.Build()
		requireErrContains(t, err, "cron_test.go:")
		requireErrContains(t, err, "invalid cron schedule")
	})

	t.Run("unsatisfiable feb 30 rejected at build", func(t *testing.T) {
		app := core.New(core.App{}, cron.New(cron.Config{}))
		app.Cron("0 0 30 2 *").Command(emptyCmd)
		err := app.Build()
		requireErrContains(t, err, "cron_test.go:")
		requireErrContains(t, err, "never triggers")
	})

	t.Run("required normal input field rejected on cron command", func(t *testing.T) {
		type reqIn struct {
			Target string `json:"target" validate:"required"`
		}
		app := core.New(core.App{}, cron.New(cron.Config{}))
		app.Cron("@hourly").Command(func(context.Context, reqIn) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
		err := app.Build()
		requireErrContains(t, err, "cron_test.go:")
		requireErrContains(t, err, "target: is required")
	})

	t.Run("required normal input in WithCron middleware rejected", func(t *testing.T) {
		type mwIn struct {
			Tenant string `json:"tenant" validate:"required"`
		}
		app := core.New(core.App{}, cron.New(cron.Config{}))
		app.WithCron(func(ctx context.Context, _ mwIn, next core.Next) core.NoErrors {
			return next(ctx)
		}).Cron("@hourly").Command(emptyCmd)
		err := app.Build()
		requireErrContains(t, err, "tenant: is required")
	})

	t.Run("cron on branch rejected cleanly", func(t *testing.T) {
		app := core.New(core.App{}, cron.New(cron.Config{}))
		app.Cron("@hourly").Branch()
		err := app.Build()
		requireErrContains(t, err, "CRON cannot be used as a Branch prefix")
	})

	t.Run("optional json and outside http header allowed on shared command", func(t *testing.T) {
		type envName string
		type sharedIn struct {
			DryRun bool    `json:"dry_run"`
			Token  string  `http:"header=Authorization" validate:"required"`
			Env    envName `ext:"env"`
		}
		app := core.New(core.App{}, web.New(web.Config{}), cron.New(cron.Config{}))
		app.Decorate("env", envName("prod"))
		var saw sharedIn
		cmd := app.HTTP("POST /sync").Cron("@daily").Command(func(_ context.Context, in sharedIn) (core.NoOutput, core.NoErrors) {
			saw = in
			return core.NoOutput{}, nil
		})
		if err := app.Build(); err != nil {
			t.Fatalf("Build error = %v", err)
		}
		if err := cron.Trigger(t.Context(), app, cmd.Info()); err != nil {
			t.Fatalf("Trigger error = %v", err)
		}
		if saw.DryRun || saw.Token != "" || saw.Env != "prod" {
			t.Fatalf("unexpected input on cron trigger: %+v", saw)
		}
	})
}

type cronFailure struct {
	core.Unavailable[cronFailure]
	Detail string `json:"detail"`
}

func wrapCronFailure(err error) error {
	return fmt.Errorf("wrapped: %w", err)
}

func TestWithCronAndErrorIdentity(t *testing.T) {
	valErr := cronFailure{Detail: "db down"}
	wrappedPtrErr := wrapCronFailure(&cronFailure{Detail: "ptr"})
	untypedErr := errors.New("boom")

	type dep struct{ Err error }
	type depIn struct {
		Dep dep `ext:"dep"`
	}

	for _, tc := range []struct {
		name     string
		err      error
		wantCode string
	}{
		{"nil", nil, ""},
		{"value failure", valErr, "cron_failure"},
		{"wrapped pointer failure", wrappedPtrErr, "cron_failure"},
		{"untyped error", untypedErr, "internal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mwSaw   error
				mwOrder []string
				onErrMu sync.Mutex
				onErr   error
				onCmd   *core.Info
			)
			app := core.New(core.App{}, cron.New(cron.Config{
				OnError: func(cmd *core.Info, err error) {
					onErrMu.Lock()
					defer onErrMu.Unlock()
					onCmd, onErr = cmd, err
				},
			}))
			app.Decorate("dep", dep{Err: tc.err})
			cmd := app.With(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
				mwOrder = append(mwOrder, "all")
				mwSaw = next(ctx)
				return mwSaw
			}).WithCron(func(ctx context.Context, in depIn, next core.Next) core.Err[cronFailure] {
				mwOrder = append(mwOrder, "cron")
				if in.Dep.Err != nil {
					return in.Dep.Err
				}
				return next(ctx)
			}).Cron("@hourly").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				mwOrder = append(mwOrder, core.Current(ctx).Channel)
				return core.NoOutput{}, nil
			})

			trigErr := cron.Trigger(t.Context(), app, cmd.Info())
			if mwSaw != tc.err || !errors.Is(mwSaw, tc.err) {
				t.Fatalf("middleware error identity broken: got %T(%v), want %T(%v)", mwSaw, mwSaw, tc.err, tc.err)
			}
			if tc.err == nil {
				if trigErr != nil || onErr != nil {
					t.Fatalf("unexpected errors: trig=%v onErr=%v", trigErr, onErr)
				}
				if strings.Join(mwOrder, ",") != "all,cron,cron" {
					t.Fatalf("order = %v", mwOrder)
				}
				return
			}
			pubTrig, ok := errors.AsType[*core.Error](trigErr)
			if !ok || pubTrig.Code != tc.wantCode {
				t.Fatalf("Trigger err = %#v, want code %q", trigErr, tc.wantCode)
			}
			if onCmd != cmd.Info() || onErr != tc.err {
				t.Fatalf("OnError got (%v, %v), want (%v, %v)", onCmd, onErr, cmd.Info(), tc.err)
			}
		})
	}
}

func TestServeExecutionAndGracefulShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		runs   atomic.Int32
		hitTwo = make(chan struct{})
		once   sync.Once
	)
	app := core.New(core.App{}, cron.New(cron.Config{}))
	app.Cron("@every 10ms").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
		if core.Current(ctx).Channel != "cron" {
			t.Errorf("Channel = %q, want cron", core.Current(ctx).Channel)
		}
		if runs.Add(1) >= 2 {
			once.Do(func() { close(hitTwo) })
		}
		return core.NoOutput{}, nil
	})

	done := make(chan error, 1)
	go func() {
		done <- app.Exec(ctx)
	}()

	select {
	case <-hitTwo:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for cron runs, got %d", runs.Load())
	}
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Exec returned %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit after cancellation")
	}
}

func TestServeWaitsForActiveJob(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	entered := make(chan struct{})
	release := make(chan struct{})
	var (
		enterOnce sync.Once
		finished  atomic.Bool
	)
	app := core.New(core.App{}, cron.New(cron.Config{}))
	app.Cron("@every 5ms").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		enterOnce.Do(func() { close(entered) })
		<-release
		finished.Store(true)
		return core.NoOutput{}, nil
	})

	done := make(chan error, 1)
	go func() {
		done <- app.Exec(ctx)
	}()

	<-entered
	cancel()

	select {
	case err := <-done:
		t.Fatalf("Serve returned early (%v) before active job finished", err)
	case <-time.After(30 * time.Millisecond):
	}

	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Exec returned %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after active job released")
	}
	if !finished.Load() {
		t.Fatal("active job did not complete before Serve returned")
	}
}

func TestServeZeroJobs(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	app := core.New(core.App{}, cron.New(cron.Config{}))
	done := make(chan error, 1)
	go func() {
		done <- app.Exec(ctx)
	}()

	select {
	case err := <-done:
		t.Fatalf("Serve returned early (%v) before cancellation", err)
	case <-time.After(20 * time.Millisecond):
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Exec returned %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after cancellation")
	}
}

func TestServeOverlapSuppressionAndAllowance(t *testing.T) {
	t.Run("overlap false suppresses concurrent execution", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var (
			slowStarts atomic.Int32
			slowActive atomic.Int32
			probeTicks atomic.Int32
			started    = make(chan struct{})
			probeReady = make(chan struct{})
			release    = make(chan struct{})
			startOnce  sync.Once
			probeOnce  sync.Once
		)
		app := core.New(core.App{}, cron.New(cron.Config{Overlap: false}))
		app.Cron("@every 5ms").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			slowStarts.Add(1)
			if slowActive.Add(1) != 1 {
				t.Errorf("concurrent slow execution observed")
			}
			defer slowActive.Add(-1)
			startOnce.Do(func() { close(started) })
			<-release
			return core.NoOutput{}, nil
		})
		app.Cron("@every 5ms").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			if probeTicks.Add(1) >= 6 {
				probeOnce.Do(func() { close(probeReady) })
			}
			return core.NoOutput{}, nil
		})

		done := make(chan error, 1)
		go func() { done <- app.Exec(ctx) }()

		<-started
		<-probeReady
		if got := slowStarts.Load(); got != 1 {
			close(release)
			t.Fatalf("slowStarts = %d, want 1 while first run is blocked", got)
		}
		close(release)
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Exec = %v", err)
		}
	})

	t.Run("overlap true allows concurrent execution", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var (
			active    atomic.Int32
			maxActive atomic.Int32
			entered   = make(chan struct{}, 8)
			release   = make(chan struct{})
		)
		app := core.New(core.App{}, cron.New(cron.Config{Overlap: true}))
		app.Cron("@every 5ms").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer active.Add(-1)
			entered <- struct{}{}
			<-release
			return core.NoOutput{}, nil
		})

		done := make(chan error, 1)
		go func() { done <- app.Exec(ctx) }()

		<-entered
		<-entered
		close(release)
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Exec = %v", err)
		}
		if maxActive.Load() < 2 {
			t.Fatalf("maxActive = %d, want >= 2", maxActive.Load())
		}
	})
}

func TestServeOnErrorAndDefaultLogger(t *testing.T) {
	t.Run("custom OnError", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var (
			mu      sync.Mutex
			gotCmd  *core.Info
			gotErr  error
			errSeen = make(chan struct{})
			once    sync.Once
		)
		app := core.New(core.App{}, cron.New(cron.Config{
			OnError: func(cmd *core.Info, err error) {
				mu.Lock()
				gotCmd, gotErr = cmd, err
				mu.Unlock()
				once.Do(func() { close(errSeen) })
			},
		}))
		cmd := app.Cron("@every 5ms").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[cronFailure]) {
			return core.NoOutput{}, cronFailure{Detail: "bad"}
		})

		done := make(chan error, 1)
		go func() { done <- app.Exec(ctx) }()

		<-errSeen
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Exec = %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if gotCmd != cmd.Info() {
			t.Fatalf("OnError cmd = %v, want %v", gotCmd, cmd.Info())
		}
		if e, ok := errors.AsType[cronFailure](gotErr); !ok || e.Detail != "bad" {
			t.Fatalf("OnError err = %#v, want cron_failure", gotErr)
		}
	})

	t.Run("default slog handler logs failed job", func(t *testing.T) {
		var buf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		defer slog.SetDefault(prev)

		app := core.New(core.App{}, cron.New(cron.Config{}))
		cmd := app.Cron("@hourly").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[cronFailure]) {
			return core.NoOutput{}, errors.New("offline")
		})
		if err := cron.Trigger(t.Context(), app, cmd.Info()); err == nil {
			t.Fatal("expected error from Trigger")
		}
		if strings.Count(buf.String(), "\n") != 1 || !strings.Contains(buf.String(), "cron job failed") || !strings.Contains(buf.String(), "offline") {
			t.Fatalf("expected slog output, got %q", buf.String())
		}
	})
}

func TestTriggerEdgeCases(t *testing.T) {
	if err := cron.Trigger(t.Context(), nil, &core.Info{}); err == nil {
		t.Fatal("expected error for nil app")
	}
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	app := core.New(core.App{}, web.New(web.Config{}), cron.New(cron.Config{Location: ny}))
	httpOnly := app.HTTP("GET /ping").Command(emptyCmd)
	var firstCount, secondCount int
	first := app.Cron("@hourly").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		firstCount++
		return core.NoOutput{}, nil
	})
	second := app.Cron("@hourly").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		secondCount++
		return core.NoOutput{}, nil
	})

	if err := cron.Trigger(t.Context(), app, nil); err == nil {
		t.Fatal("expected error for nil info")
	}
	if err := cron.Trigger(t.Context(), app, httpOnly.Info()); err == nil {
		t.Fatal("expected error for non-cron command")
	}
	if err := cron.Trigger(t.Context(), app, second.Info()); err != nil {
		t.Fatalf("Trigger(second) = %v", err)
	}
	if firstCount != 0 || secondCount != 1 {
		t.Fatalf("counts = (%d, %d), want (0, 1)", firstCount, secondCount)
	}
	if err := cron.Trigger(t.Context(), app, first.Info()); err != nil {
		t.Fatalf("Trigger(first) = %v", err)
	}
	if firstCount != 1 || secondCount != 1 {
		t.Fatalf("counts = (%d, %d), want (1, 1)", firstCount, secondCount)
	}

	noCronApp := core.New(core.App{}, web.New(web.Config{}))
	c := noCronApp.HTTP("GET /only").Command(emptyCmd)
	if err := cron.Trigger(t.Context(), noCronApp, c.Info()); err == nil {
		t.Fatal("expected error when app has no cron channel")
	}

	s := cron.New(cron.Config{})
	if err := s.Serve(channel.Key{}, t.Context()); err == nil {
		t.Fatal("expected error calling Serve before Build")
	}
	if err := s.Attach(channel.Key{}, nil); err == nil {
		t.Fatal("expected error calling Attach with nil Built")
	}
}

func TestConcurrentWebAndCronExec(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	addrCh := make(chan string, 1)
	cronRan := make(chan struct{})
	var cronOnce sync.Once
	var cronHits atomic.Int32

	app := core.New(
		core.App{},
		web.New(web.Config{
			Addr: "127.0.0.1:0",
			OnReady: func(addr string) {
				addrCh <- addr
			},
		}),
		cron.New(cron.Config{}),
	)
	app.HTTP("GET /health").Command(func(context.Context, core.NoInput) (string, core.NoErrors) {
		return "ok", nil
	})
	app.Cron("@every 10ms").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		if cronHits.Add(1) >= 1 {
			cronOnce.Do(func() { close(cronRan) })
		}
		return core.NoOutput{}, nil
	})

	execDone := make(chan error, 1)
	go func() {
		execDone <- app.Exec(ctx)
	}()

	var addr string
	select {
	case addr = <-addrCh:
	case <-time.After(2 * time.Second):
		t.Fatal("web server did not become ready")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HTTP GET /health failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "ok") {
		t.Fatalf("unexpected HTTP response: %d %q", resp.StatusCode, body)
	}

	select {
	case <-cronRan:
	case <-time.After(2 * time.Second):
		t.Fatal("cron job did not fire while web server was running")
	}

	cancel()
	select {
	case err := <-execDone:
		if err != nil {
			t.Fatalf("app.Exec returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("app.Exec did not exit after cancellation")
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

func TestTriggerWhileTickRunning(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	app := core.New(core.App{}, cron.New(cron.Config{}))
	cmd := app.Cron("@every 5ms").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		once.Do(func() { close(started) })
		<-release
		return core.NoOutput{}, nil
	})
	done := make(chan error, 1)
	go func() { done <- app.Exec(ctx) }()
	<-started
	err := cron.Trigger(t.Context(), app, cmd.Info())
	close(release)
	cancel()
	if !errors.Is(err, cron.ErrJobRunning) {
		t.Fatalf("Trigger = %v, want ErrJobRunning", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("Exec = %v", err)
	}
}

func TestTriggerOverlapAllowsConcurrentRuns(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	app := core.New(core.App{}, cron.New(cron.Config{Overlap: true}))
	cmd := app.Cron("@hourly").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		started <- struct{}{}
		<-release
		return core.NoOutput{}, nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	for range 2 {
		go func() { errs <- cron.Trigger(t.Context(), app, cmd.Info()) }()
	}
	<-started
	<-started
	close(release)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("Trigger = %v", err)
		}
	}
}

func TestOnErrorPanicRecovered(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	app := core.New(core.App{}, cron.New(cron.Config{
		OnError: func(*core.Info, error) { panic("boom") },
	}))
	cmd := app.Cron("@hourly").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[cronFailure]) {
		return core.NoOutput{}, cronFailure{Detail: "bad"}
	})
	if err := cron.Trigger(t.Context(), app, cmd.Info()); err == nil {
		t.Fatal("expected job error from Trigger")
	}
	if out := buf.String(); !strings.Contains(out, "cron OnError panicked") || !strings.Contains(out, "boom") {
		t.Fatalf("slog output = %q", out)
	}
}

type transformedCronInput struct {
	Count int `json:"count" validate:"min=1"`
}

func (in *transformedCronInput) InTransform(context.Context) error {
	in.Count = 1
	return nil
}

func TestCronZeroInputValidation(t *testing.T) {
	t.Run("builtin rules", func(t *testing.T) {
		type input struct {
			Count int `json:"count" validate:"min=1"`
		}
		app := core.New(core.App{}, cron.New(cron.Config{}))
		app.Cron("@daily").Command(func(context.Context, input) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
		requireErrContains(t, app.Build(), "count:")
	})
	t.Run("input transform can populate a field", func(t *testing.T) {
		app := core.New(core.App{}, cron.New(cron.Config{}))
		cmd := app.Cron("@daily").Command(func(context.Context, transformedCronInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
		if err := cron.Trigger(t.Context(), app, cmd.Info()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("cross-field rule can depend on a resolver", func(t *testing.T) {
		type input struct {
			Limit int `ext:"limit"`
			Count int `json:"count" validate:"ltfield=Limit"`
		}
		app := core.New(core.App{}, cron.New(cron.Config{}))
		app.Decorate("limit", 1)
		cmd := app.Cron("@daily").Command(func(context.Context, input) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
		if err := cron.Trigger(t.Context(), app, cmd.Info()); err != nil {
			t.Fatal(err)
		}
	})
}

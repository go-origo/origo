package cron_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/internal/boot"
)

func TestServeExecutionAndGracefulShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		runs   atomic.Int32
		hitTwo = make(chan struct{})
		once   sync.Once
	)
	app := boot.New(core.App{}, cron.New(cron.Config{}))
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
	app := boot.New(core.App{}, cron.New(cron.Config{}))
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
	app := boot.New(core.App{}, cron.New(cron.Config{}))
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
		app := boot.New(core.App{}, cron.New(cron.Config{Overlap: false}))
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
		app := boot.New(core.App{}, cron.New(cron.Config{Overlap: true}))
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
		app := boot.New(core.App{}, cron.New(cron.Config{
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

		app := boot.New(core.App{}, cron.New(cron.Config{}))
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

func TestOnErrorPanicRecovered(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	app := boot.New(core.App{}, cron.New(cron.Config{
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

// A daily job runs at its time without waiting a day: testing/synctest fakes
// time.Now and the timers of the scheduler inside the bubble, whose clock
// starts at 2000-01-01 00:00 UTC.
func TestServeInFakeTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var runs []time.Time
		var mu sync.Mutex
		app := boot.New(core.App{}, cron.New(cron.Config{Location: time.UTC}))
		app.Cron("0 3 * * *").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			mu.Lock()
			runs = append(runs, time.Now())
			mu.Unlock()
			return core.NoOutput{}, nil
		})
		done := make(chan error, 1)
		go func() { done <- app.Exec(ctx) }()
		time.Sleep(27*time.Hour + time.Minute)
		synctest.Wait()
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Exec = %v", err)
		}
		want := []time.Time{
			time.Date(2000, 1, 1, 3, 0, 0, 0, time.UTC),
			time.Date(2000, 1, 2, 3, 0, 0, 0, time.UTC),
		}
		mu.Lock()
		defer mu.Unlock()
		if len(runs) != len(want) || !runs[0].Equal(want[0]) || !runs[1].Equal(want[1]) {
			t.Fatalf("runs = %v, want %v", runs, want)
		}
	})
}

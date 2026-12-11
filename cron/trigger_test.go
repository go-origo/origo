package cron_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/web"
)

func TestTriggerEdgeCases(t *testing.T) {
	if err := cron.Trigger(t.Context(), nil, &core.Info{}); err == nil {
		t.Fatal("expected error for nil app")
	}
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}), cron.New(cron.Config{Location: ny}))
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

	noCronApp := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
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

func TestTriggerWhileTickRunning(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	app := core.New(channel.Key{}, core.App{}, cron.New(cron.Config{}))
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
	app := core.New(channel.Key{}, core.App{}, cron.New(cron.Config{Overlap: true}))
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

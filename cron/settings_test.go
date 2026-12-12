package cron

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
)

func noopJob(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func TestJobLocation(t *testing.T) {
	rome, err := time.LoadLocation("Europe/Rome")
	if err != nil {
		t.Skip(err)
	}
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Skip(err)
	}
	s := New(Config{})
	app := boot.New(core.App{}, s)
	utc := app.Cron("0 9 * * *").Command(noopJob)
	roman := app.Cron("0 9 * * *").Set(Location, rome).Command(noopJob)
	asia := app.Set(Location, rome).Branch()
	inherited := asia.Cron("@daily").Command(noopJob)
	own := asia.Cron("@daily").Set(Location, tokyo).Command(noopJob)
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	for cmd, want := range map[*core.Info]*time.Location{
		utc.Info(): time.UTC, roman.Info(): rome, inherited.Info(): rome, own.Info(): tokyo,
	} {
		if got := s.byInfo[cmd].sched.loc; got != want {
			t.Errorf("%s: location %v, want %v", cmd.At, got, want)
		}
	}
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	if got, want := s.byInfo[roman.Info()].sched.Next(from), time.Date(2026, 6, 1, 7, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("09:00 Rome in June = %v, want %v", got.UTC(), want)
	}
}

func TestJobOverlap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		global  bool
		set     any
		blocked bool
	}{
		{"global off, job on", false, true, false},
		{"global on, job off", true, false, true},
		{"global on, unset", true, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			app := boot.New(core.App{}, New(Config{Overlap: tc.global}))
			chain := app.Cron("@hourly")
			if tc.set != nil {
				chain = chain.Set(Overlap, tc.set)
			}
			cmd := chain.Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
				started <- struct{}{}
				<-release
				return core.NoOutput{}, nil
			})
			if err := app.Build(); err != nil {
				t.Fatal(err)
			}
			first := make(chan error, 1)
			go func() { first <- Trigger(t.Context(), app, cmd.Info()) }()
			<-started
			second := make(chan error, 1)
			go func() { second <- Trigger(t.Context(), app, cmd.Info()) }()
			if tc.blocked {
				if err := <-second; !errors.Is(err, ErrJobRunning) {
					t.Fatalf("second Trigger = %v, want ErrJobRunning", err)
				}
			} else {
				<-started
			}
			close(release)
			if err := <-first; err != nil {
				t.Fatal(err)
			}
			if !tc.blocked {
				if err := <-second; err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestJobSettingsRejectedAtBuild(t *testing.T) {
	for name, set := range map[string]func(*core.App) *core.App{
		"nil location":    func(a *core.App) *core.App { return a.Set(Location, (*time.Location)(nil)) },
		"location string": func(a *core.App) *core.App { return a.Set(Location, "Europe/Rome") },
		"overlap int":     func(a *core.App) *core.App { return a.Set(Overlap, 1) },
	} {
		t.Run(name, func(t *testing.T) {
			app := boot.New(core.App{}, New(Config{}))
			set(app).Cron("@hourly").Command(noopJob)
			if err := app.Build(); err == nil || !strings.Contains(err.Error(), "cron.") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

package cron

import (
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
)

type optionsApp struct {
	core.Core[optionsApp]
	CronOptions[optionsApp]
}

func TestCronOptionsMethods(t *testing.T) {
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Skip(err)
	}
	s := New(Config{})
	app := boot.New(optionsApp{}, s)
	cmd := app.Cron("@daily").CronLocation(tokyo).Overlap(true).Command(noopJob)
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	j := s.byInfo[cmd.Info()]
	if j.sched.loc != tokyo || !j.overlap {
		t.Fatalf("location %v, overlap %t", j.sched.loc, j.overlap)
	}
}

func TestCronOptionsValidatedAtBuild(t *testing.T) {
	app := boot.New(optionsApp{}, New(Config{}))
	app.Cron("@daily").CronLocation(nil).Command(noopJob)
	if err := app.Build(); err == nil || !strings.Contains(err.Error(), "options_test.go") || !strings.Contains(err.Error(), "cron.Location is a nil") {
		t.Fatalf("err = %v", err)
	}
}

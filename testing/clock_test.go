package origotest_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mcp"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type clockOut struct {
	Now time.Time `json:"now"`
}

func clockApp(t *testing.T, opts ...origotest.Option) (*origotest.Client, *core.Command[core.NoInput, clockOut]) {
	t.Helper()
	var cmd *core.Command[core.NoInput, clockOut]
	c := origotest.New(t, origo.Options[core.App]{
		Config: origo.Config{HTTP: &web.Config{}, CLI: &cli.Config{}, MCP: &mcp.Config{}},
		Routes: func(a *core.App) {
			cmd = a.HTTP("GET /now").CLI("now").MCP("now").Command(func(ctx context.Context, _ core.NoInput) (clockOut, core.NoErrors) {
				return clockOut{Now: core.Now(ctx)}, nil
			})
		},
	}, opts...)
	return c, cmd
}

func TestFreezeTimeOnEveryChannel(t *testing.T) {
	at := time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC)
	clock := origotest.FreezeTime(at)
	c, cmd := clockApp(t, origotest.WithClock(clock))
	// Parity fails unless Call, HTTP, CLI and MCP return the same instant.
	origotest.Parity(t, c, cmd, core.NoInput{})
	var got clockOut
	c.HTTP("GET /now").OK().Decode(&got)
	if !got.Now.Equal(at) {
		t.Fatalf("HTTP now = %v, want %v", got.Now, at)
	}
	if next := clock.Travel(2 * time.Minute); !next.Equal(at.Add(2 * time.Minute)) {
		t.Fatalf("Travel = %v", next)
	}
	c.CLI("now").OK().Decode(&got)
	if want := time.Date(2027, 1, 1, 0, 1, 0, 0, time.UTC); !got.Now.Equal(want) {
		t.Fatalf("CLI now after Travel = %v, want %v", got.Now, want)
	}
	clock.Set(at)
	c.HTTP("GET /now").OK().Decode(&got)
	if !got.Now.Equal(at) {
		t.Fatalf("now after Set = %v, want %v", got.Now, at)
	}
}

func TestNowWithoutClockIsWallTime(t *testing.T) {
	c, _ := clockApp(t)
	before := time.Now()
	var got clockOut
	c.HTTP("GET /now").OK().Decode(&got)
	if got.Now.Before(before.Add(-time.Second)) || got.Now.After(time.Now().Add(time.Second)) {
		t.Fatalf("now = %v, want about %v", got.Now, before)
	}
	if now := core.Now(context.Background()); time.Since(now) > time.Second {
		t.Fatalf("core.Now outside an invocation = %v", now)
	}
}

// Travel while commands run, for the race detector.
func TestClockConcurrentTravel(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	c, _ := clockApp(t, origotest.WithClock(clock))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { c.HTTP("GET /now").OK() })
		wg.Go(func() { clock.Travel(time.Second) })
	}
	wg.Wait()
}

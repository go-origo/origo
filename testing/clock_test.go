package origotest_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{})}},
		Register: func(a *core.App) {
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

// The test's clock wins over one the app sets in Configure, which runs later.
func TestWithClockWinsOverConfigure(t *testing.T) {
	at := time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC)
	appClock := func() time.Time { return at.AddDate(-1, 0, 0) }
	for _, tc := range []struct {
		name string
		opts []origotest.Option
		want time.Time
	}{
		{"WithClock", []origotest.Option{origotest.WithClock(origotest.FreezeTime(at))}, at},
		{"no option", nil, appClock()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := origotest.New(t, origo.Options[core.App]{
				Config:    origo.Config{Channels: []core.Channel{web.New(web.Config{})}, Clock: time.Now},
				Configure: func(cfg *origo.Config, _ *origo.Env) { cfg.Clock = appClock },
				Register: func(a *core.App) {
					a.HTTP("GET /now").Command(func(ctx context.Context, _ core.NoInput) (clockOut, core.NoErrors) {
						return clockOut{Now: core.Now(ctx)}, nil
					})
				},
			}, tc.opts...)
			var got clockOut
			c.HTTP("GET /now").OK().Decode(&got)
			if !got.Now.Equal(tc.want) {
				t.Errorf("now = %v, want %v", got.Now, tc.want)
			}
		})
	}
}

func TestWithClockNil(t *testing.T) {
	defer func() {
		if p, _ := recover().(string); !strings.Contains(p, "FreezeTime") {
			t.Errorf("WithClock(nil) panicked with %q, want it to name FreezeTime", p)
		}
	}()
	origotest.WithClock(nil)
}

// Resources and prompts are not invocations, but read the app's clock too.
func TestClockInMCPResourcesAndPrompts(t *testing.T) {
	at := time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC)
	app, err := origo.New(origo.Options[core.App]{
		Config: origo.Config{
			Clock: origotest.FreezeTime(at).Now,
			Channels: []core.Channel{mcp.New(mcp.Config{
				Resources: []mcp.Resource{{URI: "mem://now", Name: "now", Read: func(ctx context.Context) ([]mcp.ResourceContent, error) {
					return []mcp.ResourceContent{{Text: core.Now(ctx).Format(time.RFC3339)}}, nil
				}}},
				Prompts: []mcp.Prompt{{Name: "now", Get: func(ctx context.Context, _ map[string]string) (*mcp.PromptResult, error) {
					return &mcp.PromptResult{Description: core.Now(ctx).Format(time.RFC3339)}, nil
				}}},
			})},
		},
		Register: func(*core.App) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := mcp.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []string{
		`"method":"resources/read","params":{"uri":"mem://now"}`,
		`"method":"prompts/get","params":{"name":"now"}`,
	} {
		r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,`+call+`}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if !strings.Contains(w.Body.String(), "2026-12-31T23:59:00Z") {
			t.Errorf("%s = %s, want the frozen time", call, w.Body)
		}
	}
}

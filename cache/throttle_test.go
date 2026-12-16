package cache_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mcp"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

type caller struct {
	Email string `json:"email" validate:"required"`
}

type greeting struct {
	Text string `json:"text"`
}

func greet(_ context.Context, in caller) (greeting, core.NoErrors) {
	return greeting{Text: "hi " + in.Email}, nil
}

func throttled(t *testing.T, c *clock, limit cache.Limit) (*origotest.Client, *core.Command[caller, greeting]) {
	t.Helper()
	var cmd *core.Command[caller, greeting]
	client := origotest.New(t, origo.Options[core.App]{
		Config: origo.Config{HTTP: &web.Config{}, CLI: &cli.Config{}, MCP: &mcp.Config{}, WS: &ws.Config{}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[cache.Config](cfg).Now = c.Now
		},
		Routes: func(a *core.App) {
			byEmail := func(_ context.Context, in caller) string { return in.Email }
			cmd = a.HTTP("POST /greet").CLI("greet").MCP("greet").WS("greet").With(cache.Throttle("greet", limit, byEmail)).Command(greet)
		},
	})
	return client, cmd
}

func TestThrottle(t *testing.T) {
	c := newClock()
	client, cmd := throttled(t, c, cache.Limit{Max: 2, Per: time.Minute})
	// One count for the key, whatever the channel.
	client.HTTP("POST /greet", origotest.JSON(caller{"ada"})).OK()
	if _, err := cmd.Call(t.Context(), caller{"ada"}); err != nil {
		t.Fatal(err)
	}
	c.travel(30*time.Second + time.Millisecond)
	client.HTTP("POST /greet", origotest.JSON(caller{"ada"})).Status(429).Category(core.CategoryLimited).Header("Retry-After", "30")
	const wait = "too many attempts: retry in 30s"
	// MCP errors are text: origotest can't tell the category of a message that varies.
	if r := client.MCP("greet", caller{"ada"}); r.Err == nil || !strings.Contains(string(r.Body), wait) {
		t.Errorf("MCP = %s, want %q", r.Body, wait)
	}
	if r := client.CLI("greet", "--email", "ada").Category(core.CategoryLimited); r.Err == nil || r.Err.Error() != wait {
		t.Errorf("CLI = %v, want %q", r.Err, wait)
	}
	_, err := cmd.Call(t.Context(), caller{"ada"})
	if e, ok := errors.AsType[cache.TooManyAttempts](err); !ok || e.RetryAfter != 30 {
		t.Errorf("Call over the limit = %#v", err)
	}
	client.HTTP("POST /greet", origotest.JSON(caller{"bob"})).OK()

	c.travel(30 * time.Second)
	client.HTTP("POST /greet", origotest.JSON(caller{"ada"})).OK()
}

func TestThrottleParity(t *testing.T) {
	client, cmd := throttled(t, newClock(), cache.Limit{Max: 1, Per: time.Minute})
	client.HTTP("POST /greet", origotest.JSON(caller{"ada"})).OK()
	origotest.Parity(t, client, cmd, caller{"ada"})
}

func TestThrottleConcurrent(t *testing.T) {
	_, cmd := throttled(t, newClock(), cache.Limit{Max: 10, Per: time.Minute})
	var passed atomic.Int64
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			if _, err := cmd.Call(t.Context(), caller{"ada"}); err == nil {
				passed.Add(1)
			}
		})
	}
	wg.Wait()
	if passed.Load() != 10 {
		t.Errorf("passed = %d, want exactly 10", passed.Load())
	}
}

func TestThrottleBadLimit(t *testing.T) {
	for _, limit := range []cache.Limit{{}, {Max: 1}, {Per: time.Minute}, {Max: -1, Per: time.Minute}} {
		func() {
			defer func() {
				if p, _ := recover().(string); !strings.Contains(p, `"x"`) {
					t.Errorf("Throttle(%+v) panicked with %q, want the limit named", limit, p)
				}
			}()
			cache.Throttle[core.NoInput]("x", limit, nil)
		}()
	}
}

func TestHitAndClear(t *testing.T) {
	withClock(t, func(ctx context.Context, _ *clock) {
		limit := cache.Limit{Max: 1, Per: time.Minute}
		full := func(name, key string) bool {
			t.Helper()
			err := cache.Hit(ctx, name, limit, key)
			if err != nil && !errors.Is(err, cache.TooManyAttempts{RetryAfter: 60}) {
				t.Fatalf("Hit = %v", err)
			}
			return err != nil
		}
		if full("login", "ada") || !full("login", "ada") {
			t.Error("Hit does not allow exactly one attempt")
		}
		if err := cache.Clear(ctx, "login", "ada"); err != nil {
			t.Fatal(err)
		}
		if full("login", "ada") {
			t.Error("Clear kept the count")
		}
		// Names and keys never run into each other.
		if full(`a`, `b":"c`) || full(`a":"b`, `c`) {
			t.Error("two limits share a count")
		}
		long := strings.Repeat("x", 1<<16)
		if full("login", long) || !full("login", long) || full("login", long+"y") {
			t.Error("long keys are not told apart")
		}
		if err := cache.Hit(ctx, "login", cache.Limit{}, "ada"); err == nil || errors.As(err, new(cache.TooManyAttempts)) {
			t.Errorf("Hit(zero limit) = %v, want a configuration error", err)
		}
	})
}

// TestErrorIdentity guards the Go 1.27.4 Result[L] conversion bug (AGENTS.md).
func TestErrorIdentity(t *testing.T) {
	_, cmd := throttled(t, newClock(), cache.Limit{Max: 1, Per: time.Minute})
	_, _ = cmd.Call(t.Context(), caller{"ada"})
	_, err := cmd.Call(t.Context(), caller{"ada"})
	if !errors.Is(err, cache.TooManyAttempts{RetryAfter: 60}) {
		t.Errorf("err = %#v, want TooManyAttempts", err)
	}
}

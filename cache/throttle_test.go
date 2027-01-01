package cache_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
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

func throttled(t *testing.T, c *clock, limits ...cache.Limit) (*origotest.Client, *core.Command[caller, greeting]) {
	t.Helper()
	var cmd *core.Command[caller, greeting]
	client := origotest.New(t, origo.Options[core.App]{
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{}), ws.New(ws.Config{})}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[cache.Config](cfg).Now = c.Now
		},
		Register: func(a *core.App) {
			byEmail := func(_ context.Context, in caller) string { return in.Email }
			cmd = a.HTTP("POST /greet").CLI("greet").MCP("greet").WS("greet").With(cache.Throttle("greet", byEmail, limits...)).Command(greet)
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
	c.travel(time.Millisecond)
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

	// One call comes back every 30s, not all of them at once.
	c.travel(30 * time.Second)
	client.HTTP("POST /greet", origotest.JSON(caller{"ada"})).OK()
	client.HTTP("POST /greet", origotest.JSON(caller{"ada"})).Status(429)
}

func TestThrottleHeaders(t *testing.T) {
	c := newClock()
	now := c.Now()
	client, _ := throttled(t, c, cache.Limit{Max: 2, Per: time.Minute}, cache.Limit{Max: 1, Per: time.Hour})
	reset := strconv.FormatInt(now.Add(time.Hour).Unix(), 10)
	if now.Nanosecond() != 0 {
		reset = strconv.FormatInt(now.Add(time.Hour).Unix()+1, 10)
	}
	client.HTTP("POST /greet", origotest.JSON(caller{"ada"})).OK().Header("X-RateLimit-Limit", "1").Header("X-RateLimit-Remaining", "0").Header("X-RateLimit-Reset", reset)
	client.HTTP("POST /greet", origotest.JSON(caller{"ada"})).Status(429).Header("Retry-After", "3600").Header("X-RateLimit-Limit", "1").Header("X-RateLimit-Remaining", "0").Header("X-RateLimit-Reset", reset)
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
	minute := cache.Limit{Max: 1, Per: time.Minute}
	for _, limits := range [][]cache.Limit{
		nil, {{}}, {{Max: 1}}, {{Per: time.Minute}}, {{Max: -1, Per: time.Minute}}, {{Max: 2, Per: 1}},
		{{Max: 1, Per: cache.Forever}}, {minute, {Max: 5, Per: time.Minute}}, {minute, {}},
	} {
		func() {
			defer func() {
				if p, _ := recover().(string); !strings.Contains(p, `"x"`) {
					t.Errorf("Throttle(%+v) panicked with %q, want the limit named", limits, p)
				}
			}()
			cache.Throttle[core.NoInput]("x", nil, limits...)
		}()
		withClock(t, func(ctx context.Context, _ *clock) {
			if err := cache.Hit(ctx, "x", "", limits...); err == nil || errors.As(err, new(cache.TooManyAttempts)) {
				t.Errorf("Hit(%+v) = %v, want a configuration error", limits, err)
			}
		})
	}
}

func TestThrottleFuncNil(t *testing.T) {
	defer func() {
		if p, _ := recover().(string); !strings.Contains(p, `"x"`) {
			t.Errorf("ThrottleFunc without a function panicked with %q, want the limit named", p)
		}
	}()
	cache.ThrottleFunc[core.NoInput]("x", nil)
}

// A plan changes the limit of each call, and an upgrade keeps what was used.
func TestThrottleFunc(t *testing.T) {
	var cmd *core.Command[caller, greeting]
	perMinute := map[string]int{"free": 2, "pro": 4}
	origotest.New(t, origo.Options[core.App]{
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[cache.Config](cfg).Now = newClock().Now
		},
		Register: func(a *core.App) {
			cmd = a.With(cache.ThrottleFunc("plan", func(_ context.Context, in caller) (string, []cache.Limit) {
				max, ok := perMinute[in.Email]
				if !ok {
					return in.Email, nil
				}
				return in.Email, []cache.Limit{{Max: max, Per: time.Minute}}
			})).Command(greet)
		},
	})
	passed := func(email string) int {
		for n := range 10 {
			if _, err := cmd.Call(t.Context(), caller{email}); err != nil {
				if !errors.As(err, new(cache.TooManyAttempts)) {
					t.Fatalf("%s: %v", email, err)
				}
				return n
			}
		}
		return 10
	}
	if free, pro := passed("free"), passed("pro"); free != 2 || pro != 4 {
		t.Errorf("passed free = %d, pro = %d, want 2 and 4", free, pro)
	}
	perMinute["pro"] = 8
	if more := passed("pro"); more != 0 {
		t.Errorf("a full limit that doubled let %d calls through, want its use carried over", more)
	}
	if _, err := cmd.Call(t.Context(), caller{"unknown"}); err == nil || errors.As(err, new(cache.TooManyAttempts)) {
		t.Errorf("no limits = %v, want a configuration error, not a free pass", err)
	}
}

func TestHitAndClear(t *testing.T) {
	withClock(t, func(ctx context.Context, _ *clock) {
		limit := cache.Limit{Max: 1, Per: time.Minute}
		full := func(name, key string) bool {
			t.Helper()
			err := cache.Hit(ctx, name, key, limit)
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
		// A client can't use up the count of a long key by sending its hash.
		sum := sha256.Sum256([]byte(long))
		if full("login", "sha256:"+hex.EncodeToString(sum[:])) {
			t.Error("a short key shares the count of a long one")
		}
	})
}

// Calls that collide on one key must all be counted, not fail for losing races.
func TestHitUnderContention(t *testing.T) {
	withClock(t, func(ctx context.Context, _ *clock) {
		limit := cache.Limit{Max: 2000, Per: time.Hour}
		var wg sync.WaitGroup
		for range limit.Max {
			wg.Go(func() {
				if err := cache.Hit(ctx, "global", "", limit); err != nil {
					t.Errorf("Hit = %v", err)
				}
			})
		}
		wg.Wait()
		if err := cache.Hit(ctx, "global", "", limit); !errors.As(err, new(cache.TooManyAttempts)) {
			t.Errorf("Hit over the limit = %v: some call was not counted", err)
		}
	})
}

// A count that is used up for less time than a call takes must not expire under it: Hit
// reads the clock once, and so never tries again.
func TestHitHighRate(t *testing.T) {
	var reads atomic.Int64
	start := time.Now()
	slow := func() time.Time { return start.Add(time.Duration(reads.Add(1)) * 10 * time.Microsecond) }
	const calls = 1000
	if err := run(t, nil, func(cfg *cache.Config) { cfg.Now = slow }, func(ctx context.Context) {
		for range calls {
			if err := cache.Hit(ctx, "api", "k", cache.Limit{Max: 1_000_000_000, Per: time.Hour}); err != nil {
				t.Fatal(err)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	if n := reads.Load(); n != calls {
		t.Errorf("%d calls read the clock %d times: some were counted again", calls, n)
	}
}

// wait returns the seconds Hit asks to wait, or 0 when it lets the call through.
func wait(t *testing.T, ctx context.Context, limits ...cache.Limit) int {
	t.Helper()
	err := cache.Hit(ctx, "x", "k", limits...)
	if over, ok := errors.AsType[cache.TooManyAttempts](err); ok {
		return over.RetryAfter
	}
	if err != nil {
		t.Fatal(err)
	}
	return 0
}

func TestLimitGivesCallsBackOneByOne(t *testing.T) {
	withClock(t, func(ctx context.Context, c *clock) {
		limit := cache.Limit{Max: 6, Per: time.Minute}
		for i := range 6 {
			if w := wait(t, ctx, limit); w != 0 {
				t.Fatalf("call %d of the burst waits %ds", i, w)
			}
		}
		// Refused calls cost nothing: the wait only follows the clock.
		for range 50 {
			if w := wait(t, ctx, limit); w != 10 {
				t.Fatalf("wait = %ds, want 10", w)
			}
		}
		c.travel(9 * time.Second)
		if w := wait(t, ctx, limit); w != 1 {
			t.Errorf("wait = %ds, want 1", w)
		}
		c.travel(time.Second)
		if first, second := wait(t, ctx, limit), wait(t, ctx, limit); first != 0 || second != 10 {
			t.Errorf("after 10s: %d then %d, want one call and 10s", first, second)
		}
		// A long rest gives back Max calls, never more.
		c.travel(time.Hour)
		passed := 0
		for wait(t, ctx, limit) == 0 {
			passed++
		}
		if passed != 6 {
			t.Errorf("after an hour %d calls passed, want 6", passed)
		}
	})
}

func TestSeveralLimits(t *testing.T) {
	withClock(t, func(ctx context.Context, c *clock) {
		minute, hour := cache.Limit{Max: 2, Per: time.Minute}, cache.Limit{Max: 3, Per: time.Hour}
		if a, b, over := wait(t, ctx, minute, hour), wait(t, ctx, minute, hour), wait(t, ctx, minute, hour); a != 0 || b != 0 || over != 30 {
			t.Errorf("waits = %d, %d, %d, want the minute to stop the third for 30s", a, b, over)
		}
		// The refused call did not use the hour: one is left there.
		c.travel(time.Minute)
		if w := wait(t, ctx, hour, minute); w != 0 {
			t.Errorf("wait = %ds: a call refused by one limit used the other", w)
		}
		if w := wait(t, ctx, minute, hour); w != 19*60 {
			t.Errorf("wait = %ds, want the longest, 19m for the hour", w)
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

func BenchmarkHit(b *testing.B) {
	var cmd *core.Command[core.NoInput, core.NoOutput]
	_, err := origo.New(origo.Options[core.App]{Register: func(a *core.App) {
		cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			b.ReportAllocs()
			for b.Loop() {
				if err := cache.Hit(ctx, "bench", "k", cache.Limit{Max: 1_000_000_000, Per: time.Hour}); err != nil {
					return core.NoOutput{}, err
				}
			}
			return core.NoOutput{}, nil
		})
	}})
	if err != nil {
		b.Fatal(err)
	}
	if _, err := cmd.Call(b.Context(), core.NoInput{}); err != nil {
		b.Fatal(err)
	}
}

// Clients choose the keys of a limit: they must not choose how much memory the
// memory store takes, nor reset a count by filling it.
func TestHitMemoryStoreIsBounded(t *testing.T) {
	err := run(t, map[string]string{"CACHE_MAX_ENTRIES": "2"}, nil, func(ctx context.Context) {
		limit := cache.Limit{Max: 1, Per: time.Hour}
		hit := func(key string) error { return cache.Hit(ctx, "login", key, limit) }
		if err := errors.Join(hit("victim"), hit("a")); err != nil {
			t.Fatal(err)
		}
		for i := range 50 {
			if err := hit(strconv.Itoa(i)); !errors.Is(err, cache.ErrFull) {
				t.Fatalf("Hit of a new key in a full store = %v, want ErrFull", err)
			}
		}
		if err := hit("victim"); !errors.As(err, new(cache.TooManyAttempts)) {
			t.Fatalf("Hit of the victim after the flood = %v, want TooManyAttempts", err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	err = run(t, map[string]string{"CACHE_MAX_ENTRIES": "-1"}, nil, func(context.Context) {})
	if err == nil || !strings.Contains(err.Error(), "CACHE_MAX_ENTRIES") {
		t.Fatalf("New with a negative bound = %v, want a startup error", err)
	}
}

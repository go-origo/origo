package calls

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"example.com/auth"
	"example.com/lang"
	"example.com/topic"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/cron"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

type counted struct{ n *atomic.Int64 }

func (c counted) Write(b []byte) (int, error) {
	c.n.Add(int64(bytes.Count(b, []byte("after its command had ended"))))
	return len(b), nil
}

// A goroutine that nobody waits for: its stop is always either the command's error or logged.
func TestSkStopIsNeverLost(t *testing.T) {
	var logged, failed atomic.Int64
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(counted{&logged}, nil)))
	defer slog.SetDefault(old)
	app := newApp()
	var goroutines sync.WaitGroup
	cmd := func(c *Ctx[none]) (string, error) {
		goroutines.Go(func() { c.Ext().MustUser(); t.Error("not stopped") })
		for range time.Now().Nanosecond() % 3000 {
		}
		return "ok", nil
	}
	app.Add(cmd).Name("cmd")
	build(t, app)
	const calls = 20_000
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range calls / 8 {
				if _, err := app.Call(context.Background(), cmd, nil); err == auth.ErrSignIn {
					failed.Add(1)
				} else if err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	goroutines.Wait()
	t.Logf("%d calls: %d returned the error, %d logged it", calls, failed.Load(), logged.Load())
	if failed.Load()+logged.Load() != calls {
		t.Error("lost:", calls-failed.Load()-logged.Load())
	}
}

// A goroutine and the command are stopped together. A Wrap retries with a user.
func TestSkTwoStopsThenRetry(t *testing.T) {
	app := newApp()
	app.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
		if err := next(c); err == auth.ErrSignIn {
			return next(auth.WithUser(c, auth.User{Name: "guest"}))
		}
		return errors.New("no stop")
	})
	cmd := func(c *Ctx[none]) (string, error) {
		var wg sync.WaitGroup
		wg.Go(func() { c.Ext().MustUser() })
		wg.Wait()
		return c.Ext().MustUser().Name, c.Err()
	}
	app.Add(cmd).Name("cmd")
	build(t, app)
	for range 500 {
		if got, err := app.Call(t.Context(), cmd, nil); got != "guest" || err != nil {
			t.Fatal(got, err)
		}
	}
}

// In a handler: its own user, an explicit one, the channel, the reply, and no nesting.
func TestSkHandlerCalls(t *testing.T) {
	app := newApp()
	var target func(c *Ctx[none]) (string, error)
	target = func(c *Ctx[none]) (string, error) {
		c.SetMeta("X-Leak", "yes")
		_, err := app.Call(c, target, nil)
		has(t, err, inside)
		return fmt.Sprintf("%s/%s/%q", c.Ext().MustUser().Name, c.Ext().Lang(), c.Channel()), nil
	}
	app.Add(target).Name("target").SignedIn()
	app.Handle("GET /x", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		system := auth.WithUser(r.Context(), auth.User{Name: "system"})
		a, err1 := app.Call(r.Context(), target, nil)
		b, err2 := app.Call(lang.With(system, "it"), target, nil)
		d, err3 := app.Call(context.Background(), target, nil)
		fmt.Fprintln(w, a, err1, b, err2, d, err3)
	}))
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	_, body := get(h, "GET", "/x", "", "Authorization", "ada", "Accept-Language", "fr")
	if body != `ada/fr/"" <nil> system/it/"" <nil>  sign in first` {
		t.Error(body)
	}
}

// A stream ends soon after its goroutine is stopped.
func TestSkStreamGoroutine(t *testing.T) {
	app := newApp()
	stream := func(c *Ctx[none]) (gowuwu.Stream[int], error) {
		return func(yield func(int, error) bool) {
			var wg sync.WaitGroup
			wg.Go(func() { c.Ext().MustUser() })
			wg.Wait()
			for i := range 1000 {
				if !yield(i, nil) {
					return
				}
			}
		}, nil
	}
	app.Add(stream).Name("stream")
	build(t, app)
	items, _ := app.Call(t.Context(), stream, nil)
	n := 0
	var last error
	for _, err := range items {
		if last = err; err == nil {
			n++
		}
	}
	if n != 0 || last != auth.ErrSignIn {
		t.Error(n, last)
	}
}

// t.Fatal in a command that a test calls still stops the test.
func TestSkGoexit(t *testing.T) {
	done := make(chan string, 1)
	go func() {
		result := "stopped"
		defer func() { done <- result }()
		cmd := func(c *Ctx[none]) (string, error) { (&testing.T{}).SkipNow(); return "", nil }
		_, _ = gowuwu.Test(context.Background(), cmd, nil)
		result = "swallowed"
	}()
	if r := <-done; r != "stopped" {
		t.Error(r)
	}
}

type every struct {
	gowuwu.App[every]
	web.Routes[every]
	cli.CommandLine[every]
	mcp.Tools[every]
	cron.Jobs[every]
	topic.Topics[every]
}

// With every channel installed, a command that isn't connected is reachable from none.
func TestSkNothingExposed(t *testing.T) {
	var out bytes.Buffer
	old := cli.Out
	cli.Out = &out
	defer func() { cli.Out = old }()
	logs(t)
	ran := 0
	app := gowuwu.NewApp[every]()
	app.Path("/api").TopicPrefix("x.")
	app.Add(func(*gowuwu.Ctx[none]) (string, error) { return "open", nil }).Name("open").Get("/open").CLI().MCP()
	app.Add(func(*gowuwu.Ctx[none]) (string, error) { ran++; return "hidden", nil }).Name("hidden")
	app.Handle("POST /mcp", app.MCPHandler())
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"GET", "POST"} {
		for _, p := range []string{"/hidden", "/api/hidden", "/api/"} {
			if code, _ := get(h, m, p, ""); code != 404 {
				t.Error(m, p, code)
			}
		}
	}
	spec, _ := app.Spec()
	_, list := get(h, "POST", "/api/mcp", `{"id":1,"method":"tools/list"}`)
	_, call := get(h, "POST", "/api/mcp", `{"id":1,"method":"tools/call","params":{"name":"hidden"}}`)
	cliErr := app.Exec(t.Context(), "hidden")
	_ = app.Exec(t.Context(), "help")
	all := string(spec) + list + out.String()
	if strings.Contains(all, "hidden") || !strings.Contains(all, "open") || !strings.Contains(call, "unknown tool") {
		t.Error(all, call)
	}
	has(t, cliErr, "unknown arguments")
	for _, cmd := range app.Commands() {
		if cmd.Name != "hidden" {
			continue
		}
		for _, ch := range []string{"", "http", "cli", "mcp", "cron", "topic", "trpc", "direct"} {
			if err := cmd.Run(t.Context(), gowuwu.Request{Channel: ch}, func(any) error { return nil }); err == nil {
				t.Error(ch, "ran it")
			}
		}
	}
	if ran != 0 {
		t.Error(ran)
	}
}

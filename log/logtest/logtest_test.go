package logtest_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/log"
	"github.com/go-origo/origo/log/logtest"
	"github.com/go-origo/origo/mcp"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/web/middleware"
	"github.com/go-origo/origo/ws"
)

type (
	newOrder struct {
		Product int `json:"product" cli:"flag=product"`
	}
	orderID int
	order   struct {
		ID orderID `json:"id"`
	}
	tenant struct {
		ID string `http:"header=X-Tenant" cli:"flag=tenant"`
	}
)

func place(ctx context.Context, in newOrder) (order, core.NoErrors) {
	o := order{ID: orderID(in.Product * 6)}
	slog.InfoContext(ctx, "order placed", "order", o.ID)
	return o, nil
}

// options is the bootstrap of an app that imports origo/log.
func options(env map[string]string) origo.Options[core.App] {
	return origo.Options[core.App]{
		Env:    origo.NewEnv(env),
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{})}},
		Register: func(a *core.App) {
			v1 := a.Before(func(ctx context.Context, in tenant) (context.Context, core.NoErrors) {
				return log.With(ctx, "tenant", in.ID), nil
			}).Branch()
			v1.HTTP("POST /orders").CLI("orders create").Command(place)
			a.MCP("place_order").Command(place)
			a.HTTP("GET /fail").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
				panic("boom")
			})
			a.HTTP("GET /raw/{name}").Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusTeapot)
				_, _ = w.Write([]byte("tea"))
			}))
		},
	}
}

func TestAttributesOnEveryChannel(t *testing.T) {
	t.Parallel()
	o, logs := logtest.Isolate(options(nil))
	c := origotest.New(t, o)
	c.HTTP("POST /orders", origotest.Header("X-Tenant", "acme"), origotest.JSON(newOrder{Product: 7})).OK()
	logtest.AssertLogged(t, logs, slog.LevelInfo, "order placed", "order", 42,
		"tenant", "acme", "command", "logtest_test.place", "channel", "http")
	c.CLI("orders", "create", "--product", "8", "--tenant", "acme").OK()
	logtest.AssertLogged(t, logs, slog.LevelInfo, "order placed", "order", 48, "tenant", "acme", "channel", "cli")
	c.MCP("place_order", newOrder{Product: 9}).OK()
	logtest.AssertLogged(t, logs, slog.LevelInfo, "order placed", "order", 54, "channel", "mcp")

	logtest.AssertNotLogged(t, logs, slog.LevelInfo, "order placed", "order", 54, "tenant", "acme")
	logtest.AssertNotLogged(t, logs, slog.LevelError, "order placed")
	logtest.AssertNotLogged(t, logs, slog.LevelInfo, "order shipped")
	if got := len(logs.Records()); got != 4 { // and the request line
		t.Errorf("%d lines\n%s", got, logs)
	}
}

func TestRequestLine(t *testing.T) {
	t.Parallel()
	for env, level := range map[string]slog.Level{"local": slog.LevelInfo, "production": slog.LevelDebug, "": slog.LevelDebug} {
		o, logs := logtest.Isolate(options(map[string]string{"APP_ENV": env}))
		c := origotest.New(t, o)
		c.HTTP("GET /raw/cup", origotest.Query("token", "secret"), origotest.Header("X-Request-Id", "req-1")).Status(http.StatusTeapot).Header("X-Request-Id", "req-1")
		logtest.AssertLogged(t, logs, level, "GET /raw/cup 418", "method", "GET", "path", "/raw/cup", "status", 418, "bytes", 3, "request_id", "req-1")
		if s := logs.String(); strings.Contains(s, "secret") || strings.Count(s, "request_id") != 1 || !strings.Contains(s, "duration_ms=") {
			t.Errorf("%q %s", env, s)
		}
		c.HTTP("GET /missing").Status(http.StatusNotFound)
		logtest.AssertLogged(t, logs, level, "GET /missing 404")
	}
}

// The line of a WebSocket connection follows its end.
func TestRequestLineOfAWebSocket(t *testing.T) {
	t.Parallel()
	o := options(nil)
	o.Channels = append(o.Channels, ws.New(ws.Config{}))
	o, logs := logtest.Isolate(o)
	app, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{"Connection": "Upgrade", "Upgrade": "websocket", "Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ=="} {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
	for deadline := time.Now().Add(10 * time.Second); len(logs.Records()) == 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	server.Close()
	logtest.AssertLogged(t, logs, slog.LevelDebug, "GET /ws 101", "status", 101)
}

// An error of the framework and the line of its request share the ID.
func TestRequestID(t *testing.T) {
	t.Parallel()
	o, logs := logtest.Isolate(options(nil))
	c := origotest.New(t, o)
	for _, unsafe := range []string{"a b", "", strings.Repeat("x", 129), "é"} {
		before := len(logs.Records())
		c.HTTP("GET /fail", origotest.Header("X-Request-Id", unsafe)).Status(http.StatusInternalServerError)
		var ids []string
		for _, r := range logs.Records()[before:] {
			for _, a := range r.Attrs {
				if a.Key == "request_id" {
					ids = append(ids, a.Value.String())
				}
			}
		}
		if len(ids) != 2 || ids[0] != ids[1] || ids[0] == unsafe || ids[0] == "" {
			t.Errorf("X-Request-Id %q: IDs %q\n%s", unsafe, ids, logs)
		}
	}
	logtest.AssertLogged(t, logs, slog.LevelError, "command panicked", "panic.value", "boom")
	logtest.AssertLogged(t, logs, slog.LevelDebug, "GET /fail 500")
}

// Without a proxy in front, the app can ignore the ID that a client chose.
func TestIncomingRequestID(t *testing.T) {
	t.Parallel()
	for value, kept := range map[string]bool{"": true, "true": true, "false": false} {
		env := map[string]string{}
		if value != "" {
			env["LOG_INCOMING_REQUEST_ID"] = value
		}
		o := options(env)
		o.Channels[0] = web.New(web.Config{Middleware: []func(http.Handler) http.Handler{middleware.RequestID()}})
		o, logs := logtest.Isolate(o)
		origotest.New(t, o).HTTP("GET /raw/cup", origotest.Header("X-Request-Id", "chosen-by-client")).Status(http.StatusTeapot)
		if got := strings.Contains(logs.String(), "request_id=chosen-by-client"); got != kept || !strings.Contains(logs.String(), "request_id=") {
			t.Errorf("LOG_INCOMING_REQUEST_ID=%q: %s", value, logs)
		}
	}
}

// The app's own middleware is inside: its lines and the responses it writes have
// the ID and a request line, and its RequestID keeps the ID.
func TestMiddlewareOfTheApp(t *testing.T) {
	t.Parallel()
	o := options(nil)
	o.Channels[0] = web.New(web.Config{Middleware: []func(http.Handler) http.Handler{
		middleware.RequestID(middleware.WithRequestIDHeader("X-Trace")),
		func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				slog.WarnContext(r.Context(), "too many requests")
				w.WriteHeader(http.StatusTooManyRequests)
			})
		},
	}})
	o, logs := logtest.Isolate(o)
	origotest.New(t, o).HTTP("POST /orders", origotest.Header("X-Request-Id", "req-1")).
		Status(http.StatusTooManyRequests).Header("X-Request-Id", "req-1").Header("X-Trace", "req-1")
	logtest.AssertLogged(t, logs, slog.LevelWarn, "too many requests", "request_id", "req-1")
	logtest.AssertLogged(t, logs, slog.LevelDebug, "POST /orders 429", "request_id", "req-1")
}

// origo names a failed command as its other lines do, on every channel.
func TestFailedCommandHasOneName(t *testing.T) {
	t.Parallel()
	o := options(nil)
	o.Register = func(a *core.App) { a.HTTP("POST /refunds").CLI("refund").Command(refund) }
	o, logs := logtest.Isolate(o)
	c := origotest.New(t, o)
	c.HTTP("POST /refunds").Status(http.StatusInternalServerError)
	c.CLI("refund")
	for _, channel := range []string{"http", "cli"} {
		logtest.AssertLogged(t, logs, slog.LevelInfo, "refunding", "command", "logtest_test.refund", "channel", channel)
		logtest.AssertLogged(t, logs, slog.LevelError, "command failed", "command", "logtest_test.refund", "channel", channel, "error", "bank is down")
	}
}

func refund(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
	slog.InfoContext(ctx, "refunding")
	return core.NoOutput{}, errors.New("bank is down")
}

// Every app has its own lines, also when tests run in parallel.
func TestIsolateParallel(t *testing.T) {
	t.Parallel()
	for i := range 8 {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			o, logs := logtest.Isolate(options(nil))
			c := origotest.New(t, o)
			for range 20 {
				c.HTTP("POST /orders", origotest.JSON(newOrder{Product: i})).OK()
			}
			for _, r := range logs.Records() {
				if r.Message == "order placed" && !slices.ContainsFunc(r.Attrs, func(a slog.Attr) bool {
					return a.Key == "order" && a.Value.String() == strconv.Itoa(i*6)
				}) {
					t.Fatalf("a line of another app: %s", r)
				}
			}
			if got := len(logs.Records()); got != 40 {
				t.Errorf("%d lines, want 40", got)
			}
		})
	}
}

func TestIsolateReplacesTheConfiguration(t *testing.T) {
	t.Parallel()
	o := options(map[string]string{"LOG_LEVEL": "error,logtest_test=error", "LOG_CHANNEL": "daily", "LOG_DAILY_PATH": "/dev/null/logs"})
	o.Configure = func(cfg *origo.Config, _ *origo.Env) {
		origo.Section[log.Config](cfg).Handler = func(slog.Handler) slog.Handler {
			t.Error("Config.Handler ran in a test")
			return slog.DiscardHandler
		}
	}
	o, logs := logtest.Isolate(o)
	origotest.New(t, o).HTTP("POST /orders", origotest.JSON(newOrder{Product: 7})).OK()
	logtest.AssertLogged(t, logs, slog.LevelInfo, "order placed")
}

func TestLoggersWithAttributesAndGroups(t *testing.T) {
	t.Parallel()
	o := options(nil)
	routes := o.Register
	o.Register = func(a *core.App) {
		routes(a)
		a.CLI("grouped").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			slog.With("a", 1).WithGroup("g").With("b", 2).InfoContext(log.With(ctx, "tenant", 7), "grouped",
				slog.Group("c", "d", errors.New("bad")), slog.Group("", "e", 5))
			return core.NoOutput{}, nil
		})
	}
	o, logs := logtest.Isolate(o)
	origotest.New(t, o).CLI("grouped").OK()
	logtest.AssertLogged(t, logs, slog.LevelInfo, "grouped", "a", 1, "g.b", 2, "g.c.d", "bad", "g.e", 5, "tenant", 7,
		slog.Group("g", "b", 2))
}

type failingTB struct {
	testing.TB
	message string
}

func (*failingTB) Helper() {}

func (f *failingTB) Fatalf(format string, args ...any) {
	f.message = fmt.Sprintf(format, args...)
}

func TestAssertionFailures(t *testing.T) {
	t.Parallel()
	o, logs := logtest.Isolate(options(nil))
	c := origotest.New(t, o)
	var tb failingTB
	logtest.AssertLogged(&tb, logs, slog.LevelInfo, "order placed")
	if !strings.Contains(tb.message, "nothing was logged") {
		t.Errorf("message = %q", tb.message)
	}
	c.CLI("orders", "create", "--product", "7", "--tenant", "acme").OK()
	logtest.AssertLogged(&tb, logs, slog.LevelInfo, "order placed", "order", 43)
	if !strings.Contains(tb.message, `no such line was logged: INFO "order placed" order=43`) || !strings.Contains(tb.message, `INFO "order placed" order=42 tenant=acme`) {
		t.Errorf("message = %q", tb.message)
	}
	tb.message = ""
	logtest.AssertNotLogged(&tb, logs, slog.LevelInfo, "order placed", "order", 42)
	if !strings.Contains(tb.message, "unexpected line") {
		t.Errorf("message = %q", tb.message)
	}
}

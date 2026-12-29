package sentry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sentrygo "github.com/getsentry/sentry-go"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/sentry"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/web/middleware"
)

// What a request holds and no event may.
const (
	secretBody   = "4111-1111-1111-1111"
	secretToken  = "Bearer-7f3a"
	secretCookie = "session-9c2e"
	secretQuery  = "reset-51bd"
	secretMail   = "ada@example.com"
)

var errDisk = errors.New("disk is full")

type soldOut struct{ core.Conflict[soldOut] }

// event is what the tests read of an event a server got.
type event struct {
	Environment string            `json:"environment"`
	Release     string            `json:"release"`
	Tags        map[string]string `json:"tags"`
	Fingerprint []string          `json:"fingerprint"`
	User        map[string]any    `json:"user"`
	Request     map[string]any    `json:"request"`
	Exception   []struct {
		Type       string `json:"type"`
		Value      string `json:"value"`
		Stacktrace *struct {
			Frames []struct {
				Function string `json:"function"`
				Module   string `json:"module"`
			} `json:"frames"`
		} `json:"stacktrace"`
	} `json:"exception"`
}

func (e event) message() string {
	if len(e.Exception) == 0 {
		return ""
	}
	return e.Exception[len(e.Exception)-1].Value
}

// innermost returns the function where the stack of the outermost error ends.
func (e event) innermost() string {
	if len(e.Exception) == 0 {
		return ""
	}
	st := e.Exception[len(e.Exception)-1].Stacktrace
	if st == nil || len(st.Frames) == 0 {
		return ""
	}
	return st.Frames[len(st.Frames)-1].Function
}

// server takes envelopes as Sentry does.
type server struct {
	dsn string
	mu  sync.Mutex
	raw bytes.Buffer
	got []event
}

func newServer(t *testing.T) *server {
	t.Helper()
	s := &server{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.URL.Path != "/api/7/envelope/" || r.Header.Get("Content-Encoding") != "" {
			t.Errorf("%s %s: %v", r.Method, r.URL, err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.raw.Write(body)
		lines := bytes.Split(body, []byte("\n"))
		for i, line := range lines[:len(lines)-1] {
			var item struct{ Type string }
			if json.Unmarshal(line, &item) != nil || item.Type != "event" {
				continue
			}
			var e event
			if err := json.Unmarshal(lines[i+1], &e); err != nil {
				t.Error(err)
			}
			s.got = append(s.got, e)
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	s.dsn = dsnOf(srv)
	return s
}

func dsnOf(srv *httptest.Server) string {
	return strings.Replace(srv.URL, "://", "://publickey@", 1) + "/7"
}

func (s *server) events() []event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.got)
}

type importInput struct {
	Card  string `json:"card"`
	Mail  string `json:"mail"`
	Token string `http:"header=Authorization" cli:"flag=token" mcp:"header=Authorization"`
	Sid   string `http:"cookie=sid" cli:"flag=sid" mcp:"header=Sid"`
	Reset string `http:"query=reset" cli:"flag=reset" mcp:"header=Reset"`
}

// statementError hides its cause, as the errors of origo/database do.
type statementError struct{ cause error }

func (statementError) Error() string   { return "the statement failed" }
func (e statementError) Unwrap() error { return e.cause }

func explode() { panic("boom") }

func refresh(ctx context.Context) { origo.Report(ctx, fmt.Errorf("refresh search: %w", errDisk)) }

func routes(a *core.App) {
	store := a.Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, fmt.Errorf("store: %w", errDisk)
	})
	a.HTTP("POST /import").CLI("import").MCP("import").Command(func(ctx context.Context, _ importInput) (core.NoOutput, core.NoErrors) {
		_, err := store.Call(ctx, core.NoInput{})
		return core.NoOutput{}, fmt.Errorf("import: %w", errors.Join(err, errors.New("cleanup failed")))
	})
	a.HTTP("POST /crash").CLI("crash").Command(func(context.Context, importInput) (core.NoOutput, core.NoErrors) {
		explode()
		return core.NoOutput{}, nil
	})
	a.HTTP("POST /handled").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
		refresh(ctx)
		return core.NoOutput{}, nil
	})
	a.HTTP("POST /statement").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, statementError{fmt.Errorf("invalid input syntax for type integer: %q", secretMail)}
	})
	a.HTTP("POST /declared").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[soldOut]) {
		return core.NoOutput{}, soldOut{}
	})
}

func options(dsn string, env map[string]string) origo.Options[core.App] {
	vars := map[string]string{"SENTRY_DSN": dsn}
	maps.Copy(vars, env)
	return origo.Options[core.App]{
		Env: origo.NewEnv(vars),
		Config: origo.Config{
			Channels: []core.Channel{
				web.New(web.Config{Middleware: []func(http.Handler) http.Handler{middleware.RequestID()}}),
				cli.New(cli.Config{Out: io.Discard, Err: io.Discard}),
				mcp.New(mcp.Config{}),
			},
		},
		Register: routes,
	}
}

// quiet drops the log lines of the errors the tests cause.
func quiet(t *testing.T) {
	t.Helper()
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	t.Cleanup(func() { slog.SetDefault(prev) })
}

// eventsOf runs f with a client of an app and returns what the server got.
func eventsOf(t *testing.T, s *server, o origo.Options[core.App], f func(c *origotest.Client)) []event {
	t.Helper()
	quiet(t)
	t.Run("app", func(t *testing.T) { f(origotest.New(t, o)) }) // its end closes the app, which sends the rest
	return s.events()
}

func TestEvents(t *testing.T) {
	s := newServer(t)
	var requestID string
	got := eventsOf(t, s, options(s.dsn, map[string]string{"APP_NAME": "shop", "APP_VERSION": "1.4.0", "APP_ENV": "staging"}), func(c *origotest.Client) {
		body := origotest.JSON(map[string]any{"card": secretBody, "mail": secretMail})
		private := []origotest.RequestOption{body, origotest.Header("Authorization", secretToken), origotest.Header("Cookie", "sid="+secretCookie)}
		requestID = c.HTTP("POST /import?reset="+secretQuery, private...).Status(500).Headers.Get("X-Request-Id")
		c.HTTP("POST /declared").Status(409)
		c.HTTP("POST /import", origotest.JSON(map[string]any{"card": 1})).Status(400)
		c.CLI("import", "--card="+secretBody, "--token="+secretToken)
		c.MCP("import", map[string]any{"card": secretBody})
		c.HTTP("POST /crash?reset="+secretQuery, private...).Status(500)
		c.HTTP("POST /handled").OK()
		c.HTTP("POST /statement").Status(500)
	})
	if len(got) != 6 {
		t.Fatalf("got %d events, want one for each unexpected error: %+v", len(got), got)
	}
	for i, ch := range []string{"http", "cli", "mcp"} {
		e := got[i]
		if !strings.HasPrefix(e.message(), "import: store: disk is full") || e.innermost() != "" {
			t.Errorf("%s: message %q with a stack that ends in %q", ch, e.message(), e.innermost())
		}
		if e.Tags["channel"] != ch || e.Tags["command"] != "POST /import" || e.Environment != "staging" || e.Release != "shop@1.4.0" {
			t.Errorf("%s: event %+v", ch, e)
		}
		if len(e.Fingerprint) != 0 {
			t.Errorf("%s: fingerprint %q for an error without a type of its own", ch, e.Fingerprint)
		}
	}
	if id := got[0].Tags["request_id"]; id == "" || id != requestID {
		t.Errorf("request_id = %q, want that of the response, %q", id, requestID)
	}
	if e := got[3]; e.message() != "panic: boom" || e.innermost() != "explode" || len(e.Fingerprint) != 0 {
		t.Errorf("panic: %q ends in %q, fingerprint %q", e.message(), e.innermost(), e.Fingerprint)
	}
	if e := got[4]; e.message() != "refresh search: disk is full" || e.innermost() != "refresh" {
		t.Errorf("origo.Report: %q ends in %q, want the caller of Report", e.message(), e.innermost())
	}
	if e := got[5]; e.message() != "the statement failed" || len(e.Exception) != 2 || e.Exception[0].Value != "" || e.Exception[0].Type == "" {
		t.Errorf("a wrapped error: %+v, want only its type", e.Exception)
	}
	for _, e := range got {
		if e.User != nil || e.Request != nil {
			t.Errorf("event of %s has a user (%v) or a request (%v)", e.Tags["command"], e.User, e.Request)
		}
	}
	for _, secret := range []string{secretBody, secretToken, secretCookie, secretQuery, secretMail, "192.0.2.1"} {
		if strings.Contains(s.raw.String(), secret) {
			t.Errorf("an envelope has %q", secret)
		}
	}
	if sentrygo.CurrentHub().Client().IsEnabled() {
		t.Error("the module took the global hub")
	}
}

func TestEnvironmentAndRelease(t *testing.T) {
	for name, tc := range map[string]struct {
		env                  map[string]string
		environment, release string
	}{
		"nothing":     {nil, "", ""},
		"only a name": {map[string]string{"APP_NAME": "shop"}, "", ""},
		"a version":   {map[string]string{"APP_VERSION": "1.0.0"}, "", "1.0.0"},
		"its own variables": {map[string]string{
			"APP_ENV": "staging", "APP_VERSION": "1.0.0", "SENTRY_ENVIRONMENT": "canary", "SENTRY_RELEASE": "abc123", "SENTRY_SAMPLE_RATE": "1.0",
			"SENTRY_AUTH_TOKEN": "for sentry-cli", "SENTRY_ORG": "acme", "SENTRY_PROJECT": "shop",
		}, "canary", "abc123"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServer(t)
			got := eventsOf(t, s, options(s.dsn, tc.env), func(c *origotest.Client) { c.HTTP("POST /crash", origotest.JSON(map[string]any{})).Status(500) })
			if len(got) != 1 || got[0].Environment != tc.environment || got[0].Release != tc.release {
				t.Errorf("events %+v, want environment %q and release %q", got, tc.environment, tc.release)
			}
			if strings.Contains(s.raw.String(), "for sentry-cli") {
				t.Error("an envelope has the token of sentry-cli")
			}
		})
	}
}

func TestBeforeSend(t *testing.T) {
	s := newServer(t)
	o := options(s.dsn, nil)
	o.Configure = func(cfg *origo.Config, _ *origo.Env) {
		origo.Section[sentry.Config](cfg).BeforeSend = func(e *sentrygo.Event, hint *sentrygo.EventHint) *sentrygo.Event {
			if _, ok := errors.AsType[*core.PanicError](hint.OriginalException); ok {
				return nil
			}
			e.Tags["team"] = "billing"
			return e
		}
	}
	got := eventsOf(t, s, o, func(c *origotest.Client) {
		c.HTTP("POST /crash", origotest.JSON(map[string]any{})).Status(500)
		c.HTTP("POST /handled").OK()
	})
	if len(got) != 1 || got[0].Tags["team"] != "billing" {
		t.Errorf("events %+v, want only the one BeforeSend changed", got)
	}
}

// jobs stands for the queue channel, whose module needs PostgreSQL.
type jobs struct{ built *core.Built }

func (*jobs) Name() string { return "queue" }

func (j *jobs) Attach(_ channel.Key, b *core.Built) error { j.built = b; return nil }

func TestJobTag(t *testing.T) {
	quiet(t)
	s := newServer(t)
	o, ch := options(s.dsn, nil), &jobs{}
	o.Channels = []core.Channel{ch}
	var info *core.Info
	o.Register = func(a *core.App) {
		info = a.Connect(channel.Key{}, "queue", "imports.run").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			refresh(ctx)
			return core.NoOutput{}, nil
		}).Info()
	}
	app, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := info.Run(channel.Key{}, t.Context(), "queue", channel.Request{}); err != nil {
		t.Fatal(err)
	}
	if err := app.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := s.events(); len(got) != 1 || got[0].Tags["job"] != "imports.run" || got[0].Tags["channel"] != "queue" {
		t.Errorf("events %+v, want the job imports.run", got)
	}
}

// A CLI command ends the program, so its error is sent before Close returns.
func TestCloseSendsWhatIsLeft(t *testing.T) {
	quiet(t)
	s := newServer(t)
	app, err := origo.New(options(s.dsn, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Exec(t.Context(), "crash"); !errors.Is(err, core.Internal) {
		t.Fatalf("Exec = %v", err)
	}
	if err := app.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(s.events()); n != 1 {
		t.Errorf("the server got %d events, want 1", n)
	}
}

func TestServerThatDoesNotAnswer(t *testing.T) {
	release := make(chan struct{})
	hanging := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	t.Cleanup(func() { close(release); hanging.Close(); limited.Close() })

	for name, srv := range map[string]*httptest.Server{"hangs": hanging, "refuses": limited, "is down": gone} {
		t.Run(name, func(t *testing.T) {
			quiet(t)
			app, err := origo.New(options(dsnOf(srv), nil))
			if err != nil {
				t.Fatal(err)
			}
			h, err := web.Handler(app)
			if err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			for range 300 { // more than the SDK keeps
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/handled", nil))
				if rec.Code >= 300 {
					t.Fatalf("status %d", rec.Code)
				}
			}
			if d := time.Since(began); d > 5*time.Second {
				t.Errorf("300 requests took %v", d)
			}
			began = time.Now()
			if err := app.Close(t.Context()); err != nil {
				t.Errorf("Close = %v", err)
			}
			if d := time.Since(began); d > 4*time.Second {
				t.Errorf("Close took %v", d)
			}
		})
	}
}

func TestOffWithoutDSN(t *testing.T) {
	quiet(t)
	// The SDK would read the process variable by itself.
	s := newServer(t)
	t.Setenv("SENTRY_DSN", s.dsn)
	app, err := origo.New(options("", nil))
	if err != nil {
		t.Fatal(err)
	}
	_ = app.Exec(t.Context(), "crash")
	if err := app.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := s.events(); len(got) != 0 {
		t.Errorf("sent %+v without a DSN", got)
	}
}

func TestConfigErrors(t *testing.T) {
	for want, env := range map[string]map[string]string{
		"SENTRY_DSN is not the DSN":                    {"SENTRY_DSN": "https://topsecret@"},
		"SENTRY_SAMPLE_RATE must be a number":          {"SENTRY_SAMPLE_RATE": "topsecret"},
		"SENTRY_SAMPLE_RATE must be a number above 0 ": {"SENTRY_SAMPLE_RATE": "0"},
		"above 0 and at most 1":                        {"SENTRY_SAMPLE_RATE": "1.5"},
	} {
		_, err := origo.New(options("", env))
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "topsecret") {
			t.Errorf("%v: err = %v, want %q without the value", env, err, want)
		}
	}
}

func TestInspectionCommands(t *testing.T) {
	quiet(t)
	for _, tc := range []struct{ dsn, command, want string }{
		{"https://topsecret@errors.example.com/1", "about", "errors.example.com"},
		{"", "about", "off"},
		{"", "deploy:check", "SENTRY_DSN is not set"},
	} {
		var out bytes.Buffer
		if handled, _ := origo.Builtin(options(tc.dsn, nil), []string{tc.command}, &out, &out); !handled {
			t.Fatalf("%s is not a built-in command", tc.command)
		}
		if !strings.Contains(out.String(), tc.want) || strings.Contains(out.String(), "topsecret") {
			t.Errorf("%s = %s, want %q", tc.command, &out, tc.want)
		}
	}
}

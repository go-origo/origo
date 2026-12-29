package core_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/web/middleware"
	"github.com/go-origo/origo/ws"
)

var errDisk = errors.New("disk is full")

type soldOut struct{ core.Conflict[soldOut] }

// reported is one call of the Report hook.
type reported struct {
	err     error
	running core.Running
}

type hookLog struct {
	mu   sync.Mutex
	list []reported
}

func (l *hookLog) hook(ctx context.Context, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.list = append(l.list, reported{err, core.Current(ctx)})
}

func (l *hookLog) take() []reported {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.list
	l.list = nil
	return out
}

// errs returns the errors reported since the last take.
func (l *hookLog) errs() (out []error) {
	for _, r := range l.take() {
		out = append(out, r.err)
	}
	return out
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&syncWriter{w: &buf}, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// everyChannel runs the command bound as name through each channel of the root module.
func everyChannel(t *testing.T, app *core.App) map[string]func(ctx context.Context, name string) {
	t.Helper()
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	tools, err := mcp.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	post := func(ctx context.Context, h http.Handler, path, body string) {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://localhost"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	return map[string]func(context.Context, string){
		"http": func(ctx context.Context, name string) { post(ctx, h, "/"+name, "") },
		"cli":  func(ctx context.Context, name string) { _ = app.Exec(ctx, name) },
		"mcp": func(ctx context.Context, name string) {
			post(ctx, tools, "/", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
			post(ctx, tools, "/", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"`+name+`"}}`)
		},
		"ws": func(_ context.Context, name string) {
			dialWS(t, srv.Listener.Addr().String(), "/ws", "").call(t, `{"id":1,"method":"x.`+name+`"}`)
		},
		"cron": func(ctx context.Context, name string) {
			for _, cmd := range app.Commands() {
				if cmd.Address("cli") == name {
					_ = cron.Trigger(ctx, app, cmd)
				}
			}
		},
	}
}

func TestEveryChannelReportsOnce(t *testing.T) {
	var hooks hookLog
	bind := func(a *core.App, name string) *core.App {
		return a.HTTP("POST /" + name).CLI(name).MCP(name).WS("x." + name).CRON("@daily")
	}
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(nil),
		Config: origo.Config{
			Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{Out: io.Discard, Err: io.Discard}), mcp.New(mcp.Config{}), ws.New(ws.Config{Path: "/ws"}), cron.New(cron.Config{})},
			Errors:   origo.Errors{Report: hooks.hook},
		},
		Register: func(a *core.App) {
			inner := a.Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, fmt.Errorf("inner: %w", errDisk)
			})
			bind(a, "fail").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				_, err := inner.Call(ctx, core.NoInput{})
				return core.NoOutput{}, errors.Join(errors.New("outer"), err)
			})
			bind(a, "crash").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { panic(errDisk) })
			bind(a, "undeclared").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, soldOut{}
			})
			bind(a, "declared").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[soldOut]) {
				return core.NoOutput{}, soldOut{}
			})
			bind(a, "handled").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				origo.Report(ctx, errDisk)
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	log := captureLog(t)
	for ch, run := range everyChannel(t, app) {
		for name, want := range map[string]error{"fail": errDisk, "crash": errDisk, "undeclared": soldOut{}, "handled": errDisk, "declared": nil} {
			t.Run(ch+"/"+name, func(t *testing.T) {
				log.Reset()
				run(t.Context(), name)
				got := hooks.take()
				if want == nil {
					if len(got) != 0 {
						t.Errorf("reported %v, want nothing", got)
					}
					return
				}
				if len(got) != 1 || !errors.Is(got[0].err, want) {
					t.Fatalf("reported %v, want %v once", got, want)
				}
				if r := got[0].running; r.Channel != ch || r.Command.Address("cli") != name {
					t.Errorf("reported on %q by %v, want %q by %s", r.Channel, r.Command, ch, name)
				}
				if _, panicked := errors.AsType[*core.PanicError](got[0].err); panicked != (name == "crash") {
					t.Errorf("reported %T", got[0].err)
				}
				if s := log.String(); strings.Count(s, "level=ERROR") != 1 || !strings.Contains(s, "channel="+ch) || !strings.Contains(s, `command="POST /`+name+`"`) {
					t.Errorf("log = %q, want one line with the command and the channel", s)
				}
			})
		}
	}
}

// Without OnError a cron job is reported; what OnError or the job itself declares is not.
func TestCronOnErrorHandlesTheError(t *testing.T) {
	log := captureLog(t)
	var hooks hookLog
	for _, onError := range []func(*core.Info, error){nil, func(_ *core.Info, err error) { hooks.hook(context.Background(), err) }} {
		var fails, declares *core.Info
		app, err := origo.New(origo.Options[core.App]{
			Env:    origo.NewEnv(nil),
			Config: origo.Config{Channels: []core.Channel{cron.New(cron.Config{OnError: onError})}, Errors: origo.Errors{Report: hooks.hook}},
			Register: func(a *core.App) {
				fails = a.CRON("@daily").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, errDisk }).Info()
				declares = a.CRON("@daily").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[soldOut]) {
					return core.NoOutput{}, soldOut{}
				}).Info()
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		log.Reset()
		_ = cron.Trigger(t.Context(), app, fails)
		if got := hooks.errs(); len(got) != 1 || got[0] != errDisk || strings.Contains(log.String(), "cron job failed") != (onError == nil) {
			t.Errorf("got %v, log %q", got, log)
		}
		log.Reset()
		_ = cron.Trigger(t.Context(), app, declares)
		if got := hooks.errs(); (len(got) == 1) != (onError != nil) || strings.Contains(log.String(), "cron job failed") != (onError == nil) {
			t.Errorf("declared: got %v, log %q", got, log)
		}
	}
}

// reportApp runs f as the command "do" through the pipeline of the CLI.
func reportApp(t *testing.T, errs origo.Errors, f func(ctx context.Context) error) *core.App {
	t.Helper()
	app, err := origo.New(origo.Options[core.App]{
		Env:    origo.NewEnv(nil),
		Config: origo.Config{Channels: []core.Channel{cli.New(cli.Config{Out: io.Discard, Err: io.Discard})}, Errors: errs},
		Register: func(a *core.App) {
			a.CLI("do").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, f(ctx)
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return app
}

func TestReport(t *testing.T) {
	log := captureLog(t)
	other := errors.New("other")
	wrapped := fmt.Errorf("refresh search: %w", context.DeadlineExceeded)
	for name, tc := range map[string]struct {
		f    func(ctx context.Context) error
		want []error
	}{
		"nil": {func(ctx context.Context) error { origo.Report(ctx, nil); return nil }, nil},
		"what clients cause": {func(ctx context.Context) error {
			origo.Report(ctx, fmt.Errorf("checkout: %w", soldOut{}))
			origo.Report(ctx, core.ValidationErrors(core.FieldError{Field: "x", Message: "bad"}))
			return nil
		}, nil},
		"a failure of the server": {func(ctx context.Context) error { origo.Report(ctx, offline{}); return nil }, []error{offline{}}},
		"each handled error": {func(ctx context.Context) error {
			origo.Report(ctx, errDisk)
			origo.Report(ctx, errDisk)
			return nil
		}, []error{errDisk, errDisk}},
		"then returned": {func(ctx context.Context) error {
			origo.Report(ctx, wrapped)
			return wrapped
		}, []error{wrapped}},
		"then wrapped": {func(ctx context.Context) error {
			origo.Report(ctx, errDisk)
			return fmt.Errorf("save: %w", errDisk)
		}, []error{errDisk, errDisk}},
		"a sentinel that the reported error wraps": {func(ctx context.Context) error {
			origo.Report(ctx, wrapped)
			return context.DeadlineExceeded
		}, []error{wrapped, context.DeadlineExceeded}},
		"then joined with another one": {func(ctx context.Context) error {
			origo.Report(ctx, errDisk)
			return errors.Join(errDisk, other)
		}, []error{errDisk, other}},
		"an error that can't be compared": {func(ctx context.Context) error {
			origo.Report(ctx, manyErrors{errDisk})
			return manyErrors{other}
		}, []error{errDisk, other}},
		"another one returned": {func(ctx context.Context) error {
			origo.Report(ctx, errDisk)
			return other
		}, []error{errDisk, other}},
	} {
		t.Run(name, func(t *testing.T) {
			var hooks hookLog
			log.Reset()
			err := reportApp(t, origo.Errors{Report: hooks.hook}, tc.f).Exec(t.Context(), "do")
			if got := hooks.errs(); !slices.EqualFunc(got, tc.want, errors.Is) {
				t.Errorf("reported %v, want %v", got, tc.want)
			}
			if err != nil && strings.Count(log.String(), `msg="command failed"`) != 1 {
				t.Errorf("log = %q, want the error that ended the command", log)
			}
		})
	}
}

type manyErrors []error

func (m manyErrors) Error() string   { return errors.Join(m...).Error() }
func (m manyErrors) Unwrap() []error { return m }

// The tracker of the app may fail, and report that.
func TestReportInAHook(t *testing.T) {
	log := captureLog(t)
	calls := 0
	hook := func(ctx context.Context, _ error) {
		calls++
		origo.Report(ctx, errors.New("tracker is down"))
	}
	_ = reportApp(t, origo.Errors{Report: hook}, func(context.Context) error { return errDisk }).Exec(t.Context(), "do")
	if calls != 1 || strings.Count(log.String(), "tracker is down") != 1 {
		t.Errorf("the hook ran %d times, log = %q", calls, log)
	}
}

// A shutdown cuts a job off, and nothing runs it again before its next time.
func TestCronJobCutOffByAShutdownIsReported(t *testing.T) {
	log := captureLog(t)
	var hooks hookLog
	started := make(chan struct{}, 1)
	app, err := origo.New(origo.Options[core.App]{
		Env:    origo.NewEnv(nil),
		Config: origo.Config{Channels: []core.Channel{cron.New(cron.Config{})}, Errors: origo.Errors{Report: hooks.hook}},
		Register: func(a *core.App) {
			a.CRON("@every 1ms").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				started <- struct{}{}
				<-ctx.Done()
				return core.NoOutput{}, fmt.Errorf("stopped at 120 of 9000: %w", ctx.Err())
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-started; cancel() }()
	if err := app.Exec(ctx); err != nil {
		t.Errorf("Exec = %v", err)
	}
	if got := hooks.errs(); len(got) != 1 || !errors.Is(got[0], context.Canceled) || !strings.Contains(log.String(), "stopped at 120 of 9000") {
		t.Errorf("reported %v, log = %q, want the job that was cut off", got, log)
	}
}

func TestRecovererReportsAPanicOutsideACommand(t *testing.T) {
	log := captureLog(t)
	var hooks hookLog
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(nil),
		Config: origo.Config{
			Channels: []core.Channel{web.New(web.Config{Middleware: []func(http.Handler) http.Handler{middleware.Recoverer(), func(http.Handler) http.Handler {
				return http.HandlerFunc(func(http.ResponseWriter, *http.Request) { explode() })
			}}})},
			Errors: origo.Errors{Report: hooks.hook},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", nil))
	got := hooks.errs()
	if rec.Code != 500 || len(got) != 1 || strings.Count(log.String(), "level=ERROR") != 1 {
		t.Fatalf("status %d, reported %v, log = %q", rec.Code, got, log)
	}
	p, ok := errors.AsType[*core.PanicError](got[0])
	if !ok {
		t.Fatalf("reported %T", got[0])
	}
	if frame, _ := runtime.CallersFrames(p.StackTrace()).Next(); !strings.HasSuffix(frame.Function, ".explode") {
		t.Errorf("the stack starts at %s, want the function that panicked", frame.Function)
	}
}

type offline struct{ core.Unavailable[offline] }

func TestReportInNestedCall(t *testing.T) {
	captureLog(t)
	var hooks hookLog
	app, err := origo.New(origo.Options[core.App]{
		Env:    origo.NewEnv(nil),
		Config: origo.Config{Channels: []core.Channel{cli.New(cli.Config{})}, Errors: origo.Errors{Report: hooks.hook}},
		Register: func(a *core.App) {
			inner := a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				origo.Report(ctx, errDisk)
				return core.NoOutput{}, errDisk
			})
			a.CLI("do").Command(func(ctx context.Context, in core.NoInput) (core.NoOutput, core.NoErrors) {
				out, err := inner.Call(ctx, in)
				return out, err
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = app.Exec(t.Context(), "do")
	if got := hooks.errs(); len(got) != 1 || got[0] != errDisk {
		t.Errorf("reported %v, want the error of the inner command once", got)
	}
}

func TestReportOutsideAnApp(t *testing.T) {
	log := captureLog(t)
	origo.Report(t.Context(), nil)
	origo.Report(t.Context(), errDisk)
	if got := log.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "ctx of no app") || !strings.Contains(got, errDisk.Error()) {
		t.Errorf("the log has %s", got)
	}
}

func TestCanceledCallerIsNotReported(t *testing.T) {
	log := captureLog(t)
	var hooks hookLog
	app := reportApp(t, origo.Errors{Report: hooks.hook}, func(ctx context.Context) error {
		if ctx.Err() == nil { // only work of the command itself was canceled
			own, cancel := context.WithCancel(ctx)
			cancel()
			return own.Err()
		}
		origo.Report(ctx, ctx.Err())
		return fmt.Errorf("query: %w", ctx.Err())
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_ = app.Exec(ctx, "do")
	if got := hooks.errs(); len(got) != 0 || log.Len() != 0 {
		t.Errorf("reported %v and logged %q after the caller left", got, log)
	}
	_ = app.Exec(t.Context(), "do")
	if got := hooks.errs(); len(got) != 1 {
		t.Errorf("reported %v, want the cancellation the command made itself", got)
	}
	gone := reportApp(t, origo.Errors{Report: hooks.hook}, func(context.Context) error { return errDisk })
	_ = gone.Exec(ctx, "do")
	if got := hooks.errs(); len(got) != 1 {
		t.Errorf("reported %v, want the error that is not the cancellation", got)
	}
}

func TestErrorsIgnoreAndPanickingHooks(t *testing.T) {
	log := captureLog(t)
	var hooks hookLog
	fail := func(context.Context) error { return errDisk }

	_ = reportApp(t, origo.Errors{Ignore: func(err error) bool { return errors.Is(err, errDisk) }, Report: hooks.hook}, fail).Exec(t.Context(), "do")
	if got := hooks.errs(); len(got) != 0 || log.Len() != 0 {
		t.Errorf("an ignored error was reported (%v) or logged (%q)", got, log)
	}

	err := reportApp(t, origo.Errors{
		Ignore: func(error) bool { panic("ignore broke") },
		Report: func(context.Context, error) { panic("report broke") },
	}, fail).Exec(t.Context(), "do")
	if !errors.Is(err, core.Internal) {
		t.Errorf("err = %v, want the internal error", err)
	}
	for _, want := range []string{errDisk.Error(), "ignore broke", "report broke"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log = %q, want %q", log, want)
		}
	}
}

func explode() { panic("boom") }

func TestPanicError(t *testing.T) {
	captureLog(t)
	var hooks hookLog
	app := reportApp(t, origo.Errors{Report: hooks.hook}, func(context.Context) error {
		explode()
		return nil
	})
	if err := app.Exec(t.Context(), "do"); err == nil || err.Error() != "internal error" {
		t.Errorf("err = %v, want only the internal error", err)
	}
	got := hooks.errs()
	if len(got) != 1 {
		t.Fatalf("reported %v", got)
	}
	p, ok := errors.AsType[*core.PanicError](got[0])
	if !ok || p.Value != "boom" || p.Error() != "panic: boom" || p.Unwrap() != nil || !strings.Contains(p.Stack, "explode") {
		t.Fatalf("reported %#v", got[0])
	}
	if frame, _ := runtime.CallersFrames(p.StackTrace()).Next(); !strings.HasSuffix(frame.Function, ".explode") {
		t.Errorf("the stack starts at %s, want the function that panicked", frame.Function)
	}
	if err := (&core.PanicError{Value: errDisk}); !errors.Is(err, errDisk) {
		t.Error("PanicError does not wrap an error it holds")
	}
}

// A failure that a command panics with is not one it returned.
func TestPanicWithADeclaredFailureIsInternal(t *testing.T) {
	captureLog(t)
	var hooks hookLog
	app, err := origo.New(origo.Options[core.App]{
		Env:    origo.NewEnv(nil),
		Config: origo.Config{Channels: []core.Channel{cli.New(cli.Config{})}, Errors: origo.Errors{Report: hooks.hook}},
		Register: func(a *core.App) {
			wrap := func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
				if err := next(ctx); err != nil {
					return fmt.Errorf("wrapped: %w", err)
				}
				return nil
			}
			a.CLI("do").With(wrap).Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[soldOut]) { panic(soldOut{}) })
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Exec(t.Context(), "do"); !errors.Is(err, core.Internal) {
		t.Errorf("err = %v, want the internal error", err)
	}
	if got := hooks.errs(); len(got) != 1 {
		t.Errorf("reported %v, want the panic", got)
	}
}

func TestUnencodableOutputIsReportedOnce(t *testing.T) {
	captureLog(t)
	var hooks hookLog
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(nil),
		Config: origo.Config{
			Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{Out: io.Discard, Err: io.Discard}), mcp.New(mcp.Config{}), ws.New(ws.Config{Path: "/ws"}), cron.New(cron.Config{})},
			Errors:   origo.Errors{Report: hooks.hook},
		},
		Register: func(a *core.App) {
			a.HTTP("POST /value").CLI("value").MCP("value").WS("x.value").Command(func(context.Context, core.NoInput) (any, core.NoErrors) {
				return map[string]any{"f": func() {}}, nil
			})
			a.HTTP("POST /items").CLI("items").MCP("items").WS("x.items").Stream(func(_ context.Context, _ core.NoInput, s *core.Stream[any]) core.NoErrors {
				return s.Send(func() {})
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for ch, run := range everyChannel(t, app) {
		if ch == "cron" {
			continue
		}
		for _, name := range []string{"value", "items"} {
			run(t.Context(), name)
			if got := hooks.take(); len(got) != 1 || got[0].running.Channel != ch || got[0].running.Command.Address("cli") != name {
				t.Errorf("%s %s reported %v, want one error", ch, name, got)
			}
		}
	}
}

func TestMCPCallbacksReport(t *testing.T) {
	captureLog(t)
	var hooks hookLog
	config := origo.Config{
		Name: "shop",
		Channels: []core.Channel{mcp.New(mcp.Config{
			Resources: []mcp.Resource{
				{URI: "x://fail", Read: func(context.Context) ([]mcp.ResourceContent, error) { return nil, errDisk }},
				{URI: "x://crash", Read: func(context.Context) ([]mcp.ResourceContent, error) { panic(errDisk) }},
				{URI: "x://handled", Read: func(ctx context.Context) ([]mcp.ResourceContent, error) {
					origo.Report(ctx, errDisk)
					return []mcp.ResourceContent{{Text: "ok"}}, nil
				}},
			},
			Prompts: []mcp.Prompt{{Name: "none", Get: func(context.Context, map[string]string) (*mcp.PromptResult, error) { return nil, nil }}},
		})},
		Errors: origo.Errors{Report: func(ctx context.Context, err error) {
			if app, err := origo.AppOf(ctx); err != nil || app.Name != "shop" {
				t.Errorf("AppOf in the hook = %v, %v", app, err)
			}
			hooks.hook(ctx, err)
		}},
	}
	app, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Config: config})
	if err != nil {
		t.Fatal(err)
	}
	h, err := mcp.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []string{
		`"method":"resources/read","params":{"uri":"x://fail"}`,
		`"method":"resources/read","params":{"uri":"x://crash"}`,
		`"method":"resources/read","params":{"uri":"x://handled"}`,
		`"method":"prompts/get","params":{"name":"none"}`,
	} {
		for _, body := range []string{`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`, `{"jsonrpc":"2.0","id":2,` + call + `}`} {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost/", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			h.ServeHTTP(httptest.NewRecorder(), req)
		}
		if got := hooks.errs(); len(got) != 1 || strings.Contains(call, "uri") && !errors.Is(got[0], errDisk) {
			t.Errorf("%s reported %v, want one error", call, got)
		}
	}
}

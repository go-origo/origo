package core_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
)

func runTogether(count int, run func(int)) {
	start := make(chan struct{})
	var ready sync.WaitGroup
	ready.Add(count)
	var done sync.WaitGroup
	for i := range count {
		done.Go(func() {
			ready.Done()
			<-start
			run(i)
		})
	}
	ready.Wait()
	close(start)
	done.Wait()
}

func TestConcurrentBuild(t *testing.T) {
	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
	cmd := app.HTTP("GET /status").Command(compileVersion)
	var builds atomic.Int32
	app.OnBuild(func(*core.Info) error {
		builds.Add(1)
		return nil
	})

	type result struct {
		status int
		body   string
		spec   []byte
		cmds   []*core.Info
	}
	var results [32]result
	runTogether(len(results), func(i int) {
		// Give each entry point the opportunity to initiate Build.
		steps := []func(){
			func() {
				if err := app.Build(); err != nil {
					t.Errorf("Build: %v", err)
				}
			},
			func() {
				h, err := web.Handler(app)
				if err != nil {
					t.Errorf("Handler: %v", err)
					return
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
				results[i].status, results[i].body = rec.Code, rec.Body.String()
			},
			func() {
				spec, err := web.Spec(app)
				if err != nil {
					t.Errorf("Spec: %v", err)
				}
				results[i].spec = spec
			},
			func() { results[i].cmds = app.Commands() },
		}
		for offset := range steps {
			steps[(i+offset)%len(steps)]()
		}
	})
	if got := builds.Load(); got != 1 {
		t.Errorf("build hook ran %d times, want 1", got)
	}
	first := results[0]
	if first.status != http.StatusOK || first.body != `"v0.4"` || !bytes.Contains(first.spec, []byte(`"/status"`)) {
		t.Fatalf("Build did not publish the handler and spec")
	}
	for i, result := range results {
		if result.status != first.status || result.body != first.body || !bytes.Equal(result.spec, first.spec) ||
			!slices.Equal(result.cmds, []*core.Info{cmd.Info()}) {
			t.Errorf("goroutine %d received a different build result", i)
		}
	}
}

type concurrentCallerKey struct{}
type concurrentMiddlewareKey struct{}

type concurrentUser string

type concurrentCredentials struct {
	Token string `http:"header=Authorization" mcp:"header=Authorization"`
}

type concurrentIdentity struct {
	User concurrentUser `ext:"caller"`
}

type concurrentRequest struct {
	Name string         `json:"name" validate:"required"`
	User concurrentUser `ext:"caller"`
}

type concurrentResponse struct {
	Name    string `json:"name"`
	User    string `json:"user"`
	Channel string `json:"channel"`
}

func TestConcurrentTransportCalls(t *testing.T) {
	const count = 240
	ctx := t.Context()
	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}), mcp.New(mcp.Config{Path: "/mcp", RequireInitialize: true}))
	calls := make(map[string]*atomic.Int32, count)
	for i := range count {
		calls[fmt.Sprintf("user-%d", i)] = new(atomic.Int32)
	}
	app.Resolver("caller", func(ctx context.Context, in concurrentCredentials) (concurrentUser, core.NoErrors) {
		user, _ := ctx.Value(concurrentCallerKey{}).(string)
		if user != in.Token || calls[user] == nil || ctx.Value(concurrentMiddlewareKey{}) != nil {
			return "", fmt.Errorf("resolver got token %q and context user %q", in.Token, user)
		}
		calls[user].Add(1)
		return concurrentUser(user), nil
	})
	identify := func(ctx context.Context, in concurrentIdentity, next core.Next) core.NoErrors {
		if ctx.Value(concurrentCallerKey{}) != string(in.User) {
			return fmt.Errorf("middleware resolved %q for caller %q", in.User, ctx.Value(concurrentCallerKey{}))
		}
		return next(context.WithValue(ctx, concurrentMiddlewareKey{}, in.User))
	}
	cmd := app.HTTP("POST /work").MCP("work").With(identify).With(identify).
		Command(func(ctx context.Context, in concurrentRequest) (concurrentResponse, core.NoErrors) {
			if ctx.Value(concurrentCallerKey{}) != string(in.User) || ctx.Value(concurrentMiddlewareKey{}) != in.User {
				return concurrentResponse{}, fmt.Errorf("command context does not match user %q", in.User)
			}
			return concurrentResponse{in.Name, string(in.User), core.Current(ctx).Channel}, nil
		})
	handler, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRecorder()
	initReq := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{}}`))
	initReq.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(r, initReq)
	session := r.Header().Get("Mcp-Session-Id")
	if r.Code != http.StatusOK || session == "" {
		t.Fatalf("initialize = %d %s", r.Code, r.Body)
	}

	runTogether(count, func(i int) {
		user, name := fmt.Sprintf("user-%d", i), fmt.Sprintf("job-%d", i)
		ctx := context.WithValue(ctx, concurrentCallerKey{}, user)
		want := concurrentResponse{Name: name, User: user}
		switch i % 3 {
		case 0:
			want.Channel = "http"
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/work", strings.NewReader(fmt.Sprintf(`{"name":%q}`, name)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", user)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			var got concurrentResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); rec.Code != http.StatusOK || err != nil || got != want {
				t.Errorf("HTTP call %d = %d %s, want %+v", i, rec.Code, rec.Body, want)
			}
		case 1:
			want.Channel = "mcp"
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/mcp", strings.NewReader(fmt.Sprintf(
				`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"work","arguments":{"name":%q}}}`, i, name)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", user)
			req.Header.Set("Mcp-Session-Id", session)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			var rpc struct {
				ID     int
				Result struct {
					IsError bool
					Content []struct{ Text string }
				}
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &rpc); rec.Code != http.StatusOK || err != nil ||
				rpc.ID != i || rpc.Result.IsError || len(rpc.Result.Content) != 1 {
				t.Errorf("MCP call %d = %d %s", i, rec.Code, rec.Body)
				return
			}
			var got concurrentResponse
			if err := json.Unmarshal([]byte(rpc.Result.Content[0].Text), &got); err != nil || got != want {
				t.Errorf("MCP result %d = %+v, %v, want %+v", i, got, err, want)
			}
		case 2:
			got, err := cmd.Call(core.WithInput(ctx, concurrentCredentials{Token: user}), concurrentRequest{Name: name, User: "untrusted"})
			if err != nil || got != want {
				t.Errorf("Command.Call %d = %+v, %v, want %+v", i, got, err, want)
			}
		}
		if ctx.Value(concurrentMiddlewareKey{}) != nil || core.Current(ctx) != (core.Running{}) {
			t.Errorf("invocation %d modified its caller context", i)
		}
	})
	for user, counter := range calls {
		if got := counter.Load(); got != 1 {
			t.Errorf("resolver for %s ran %d times, want 1", user, got)
		}
	}
}

func TestConcurrentMiddlewareRetries(t *testing.T) {
	app := core.New(channel.Key{}, core.App{})
	type attemptKey struct{}
	type attempt struct {
		entered, release chan struct{}
		calls            int
	}
	transient := errors.New("retry this attempt")
	cmd := app.With(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		state := &attempt{entered: make(chan struct{}), release: make(chan struct{})}
		ctx = context.WithValue(ctx, attemptKey{}, state)
		first := make(chan error, 1)
		go func() { first <- next(ctx) }()
		select {
		case <-state.entered:
		case err := <-first:
			return fmt.Errorf("first next returned before entering the command: %v", err)
		}
		second := make(chan error, 1)
		go func() { second <- next(ctx) }()
		var overlap error
		select {
		case overlap = <-second:
			close(state.release)
		case <-time.After(5 * time.Second):
			close(state.release)
			firstErr, secondErr := <-first, <-second
			return fmt.Errorf("overlapping next blocked until release: first = %v, second = %v", firstErr, secondErr)
		}
		if err := <-first; !errors.Is(err, transient) {
			return fmt.Errorf("first next = %v, want %v", err, transient)
		}
		if overlap == nil || !strings.Contains(overlap.Error(), "concurrent next() calls") {
			return fmt.Errorf("overlapping next = %v, want concurrent next error", overlap)
		}
		return next(ctx)
	}).Command(func(ctx context.Context, _ core.NoInput) (int, core.NoErrors) {
		state := ctx.Value(attemptKey{}).(*attempt)
		state.calls++
		if state.calls == 1 {
			close(state.entered)
			<-state.release
			return 0, transient
		}
		return state.calls, nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	runTogether(64, func(i int) {
		if out, err := cmd.Call(t.Context(), core.NoInput{}); err != nil || out != 2 {
			t.Errorf("call %d = %d, %v, want 2, nil", i, out, err)
		}
	})
}

func TestConcurrentNestedCallsWithInput(t *testing.T) {
	app := core.New(channel.Key{}, core.App{})
	type scopeInput struct {
		Scope string `json:"scope"`
	}
	type callInput struct {
		Name string `json:"name"`
	}
	type scopeKey struct{}
	withScope := func(ctx context.Context, in scopeInput, next core.Next) core.NoErrors {
		return next(context.WithValue(ctx, scopeKey{}, in.Scope))
	}

	inner := app.With(withScope).Command(func(ctx context.Context, in callInput) (string, core.NoErrors) {
		return in.Name + ":" + ctx.Value(scopeKey{}).(string), nil
	})
	outer := app.With(withScope).Command(func(ctx context.Context, in callInput) (string, core.NoErrors) {
		parent := core.Current(ctx)
		runTogether(2, func(i int) {
			scope := fmt.Sprintf("%s-child-%d", in.Name, i)
			got, err := inner.Call(core.WithInput(ctx, scopeInput{Scope: scope}), in)
			if want := in.Name + ":" + scope; err != nil || got != want {
				t.Errorf("inner call = %q, %v, want %q", got, err, want)
			}
		})
		if got, err := inner.Call(ctx, in); err != nil || got != in.Name+":" {
			return "", fmt.Errorf("inner call without WithInput = %q, %v", got, err)
		}
		if core.Current(ctx) != parent {
			return "", errors.New("nested call changed its parent command")
		}
		return ctx.Value(scopeKey{}).(string), nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	runTogether(64, func(i int) {
		name := fmt.Sprintf("parent-%d", i)
		ctx := core.WithInput(t.Context(), scopeInput{Scope: name})
		if got, err := outer.Call(ctx, callInput{Name: name}); err != nil || got != name {
			t.Errorf("outer call = %q, %v, want %q", got, err, name)
		}
	})
}

func TestMiddlewareEarlyReturnAndPostReturnNext(t *testing.T) {
	app := core.New(channel.Key{}, core.App{})
	entered := make(chan struct{})
	release := make(chan struct{})
	bgDone := make(chan error, 1)
	var savedMu sync.Mutex
	var savedCtx context.Context
	var savedNext core.Next
	cmdFinished := false

	earlyErr := errors.New("middleware returned early")
	cmd := app.With(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		savedMu.Lock()
		savedCtx = ctx
		savedNext = next
		savedMu.Unlock()
		go func() {
			bgDone <- next(ctx)
		}()
		<-entered
		time.AfterFunc(25*time.Millisecond, func() { close(release) })
		return earlyErr
	}).Command(func(context.Context, core.NoInput) (int, core.NoErrors) {
		close(entered)
		<-release
		cmdFinished = true
		return 42, nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}

	if _, err := cmd.Call(t.Context(), core.NoInput{}); !errors.Is(err, earlyErr) {
		t.Fatalf("Call err = %v, want %v", err, earlyErr)
	}
	if !cmdFinished {
		t.Fatal("Call returned before active next() finished")
	}
	if bgErr := <-bgDone; bgErr != nil {
		t.Fatalf("in-flight next err = %v", bgErr)
	}
	savedMu.Lock()
	ctx, next := savedCtx, savedNext
	savedMu.Unlock()
	if err := next(ctx); err == nil || !strings.Contains(err.Error(), "next() called after middleware returned") {
		t.Fatalf("post-return next() err = %v, want post-return rejection", err)
	}
}

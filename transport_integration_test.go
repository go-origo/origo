package gowuwu_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

type integrationApp struct {
	gowuwu.Core[integrationApp]
}

type (
	needLogin struct {
		gowuwu.Unauthenticated[needLogin]
	}
	deniedRole   struct{ gowuwu.Forbidden[deniedRole] }
	missingItem  struct{ gowuwu.NotFound[missingItem] }
	badReasonErr struct{ gowuwu.Invalid[badReasonErr] }
)

type callerUser struct {
	Name string
}

type authCtxKey struct{}

type tokenInput struct {
	Token string `http:"header=Authorization" cli:"flag=token" mcp:"header=Authorization"`
}

type jobIn struct {
	Name  string        `json:"name" validate:"required,min=2"`
	Delay time.Duration `json:"delay" validate:"min=10ms"`
	User  callerUser    `ext:"auth"`
}

type jobOut struct {
	Status int          `http:"status=201"`
	Cookie *http.Cookie `http:"header=Set-Cookie"`
	Result jobSummary   `result:"*"`
}

type jobSummary struct {
	Name  string        `json:"name"`
	Delay time.Duration `json:"delay"`
	By    string        `json:"by"`
}

type exportOut struct {
	Type string `http:"header=Content-Type" default:"text/csv"`
	Body string `result:"*"`
}

func buildIntegrationApp(t *testing.T, cliOut *bytes.Buffer, addr string, mcpFirst bool, onReady func(string)) (*integrationApp, *gowuwu.Command[jobIn, jobOut], *atomic.Int64) {
	t.Helper()
	var authCalls atomic.Int64
	webSrv := web.New(web.Config{
		Addr:    addr,
		Title:   "Integration API",
		Version: "0.4.0",
		OnReady: onReady,
	})
	cliSrv := cli.New(cli.Config{Out: cliOut})
	mcpSrv := mcp.New(mcp.Config{Path: "/mcp", Name: "integration-mcp", Version: "0.4.0"})

	var app *integrationApp
	if mcpFirst {
		app = gowuwu.New(integrationApp{}, mcpSrv, cliSrv, webSrv)
	} else {
		app = gowuwu.New(integrationApp{}, webSrv, cliSrv, mcpSrv)
	}

	app.Resolver("auth", func(ctx context.Context, in tokenInput) (callerUser, gowuwu.Err[needLogin]) {
		authCalls.Add(1)
		if u, ok := ctx.Value(authCtxKey{}).(callerUser); ok {
			return u, nil
		}
		if in.Token == "" {
			return callerUser{}, needLogin{}
		}
		return callerUser{Name: in.Token}, nil
	})

	var httpHits, cliHits, mcpHits atomic.Int64
	requireAuth := func(ctx context.Context, _ struct {
		User callerUser `ext:"auth"`
	}, next gowuwu.Next) gowuwu.NoErrors {
		return next(ctx)
	}
	jobs := app.HTTP("/api").CLI("app").MCP("app").
		With(requireAuth).
		WithHTTP(func(ctx context.Context, in struct {
			Client string `http:"header=X-Client"`
		}, next gowuwu.Next) gowuwu.NoErrors {
			if in.Client != "" {
				httpHits.Add(1)
			}
			return next(ctx)
		}).
		WithCLI(func(ctx context.Context, in struct {
			DryRun bool `json:"dryRun"`
		}, next gowuwu.Next) gowuwu.NoErrors {
			if in.DryRun {
				cliHits.Add(1)
			}
			return next(ctx)
		}).
		WithMCP(func(ctx context.Context, in struct {
			Reason string `json:"reason" validate:"required"`
		}, next gowuwu.Next) gowuwu.Err[badReasonErr] {
			if in.Reason == "blocked" {
				return badReasonErr{}
			}
			mcpHits.Add(1)
			return next(ctx)
		}).
		Branch()

	create := jobs.HTTP("POST /jobs").CLI("job create").MCP("job_create").
		Doc(gowuwu.Doc{Summary: "Create a job"}).
		Command(func(_ context.Context, in jobIn) (jobOut, gowuwu.NoErrors) {
			return jobOut{
				Status: 201,
				Cookie: &http.Cookie{Name: "last_job", Value: in.Name, Path: "/"},
				Result: jobSummary{Name: in.Name, Delay: in.Delay * 2, By: in.User.Name},
			}, nil
		})

	public := app.HTTP("/api").CLI("app").MCP("app").Branch()
	public.HTTP("GET /export").CLI("export").MCP("export").
		Command(func(context.Context, gowuwu.NoInput) (exportOut, gowuwu.NoErrors) {
			return exportOut{Body: "id,name\n1,demo\n"}, nil
		})

	public.CLI("fail forbidden").Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.Err[deniedRole]) {
		return gowuwu.NoOutput{}, deniedRole{}
	})
	public.CLI("fail missing").Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.Err[missingItem]) {
		return gowuwu.NoOutput{}, missingItem{}
	})

	if err := app.Build(); err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	return app, create, &authCalls
}

func TestTransportsShareSingleExecutionEngine(t *testing.T) {
	for _, mcpFirst := range []bool{false, true} {
		name := "web-before-mcp"
		if mcpFirst {
			name = "mcp-before-web"
		}
		t.Run(name, func(t *testing.T) {
			var cliOut bytes.Buffer
			app, create, authCalls := buildIntegrationApp(t, &cliOut, ":0", mcpFirst, nil)

			h, err := web.Handler(app)
			if err != nil {
				t.Fatal(err)
			}

			// 1. HTTP: cookie + 201 + time.Duration + isolated from MCP's required "reason".
			req := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(`{"name":"sync","delay":"250ms"}`))
			req.Header.Set("Authorization", "ada")
			req.Header.Set("X-Client", "web-suite")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated {
				t.Fatalf("HTTP create = %d: %s", rec.Code, rec.Body)
			}
			if !strings.Contains(rec.Body.String(), `"delay":"500ms"`) || !strings.Contains(rec.Body.String(), `"by":"ada"`) {
				t.Fatalf("unexpected HTTP body: %s", rec.Body)
			}
			if cookies := rec.Result().Cookies(); len(cookies) != 1 || cookies[0].Name != "last_job" || cookies[0].Value != "sync" {
				t.Fatalf("unexpected cookies: %+v", cookies)
			}

			// 2. HTTP raw CSV export (CLI/MCP receive only the string result).
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/export", nil))
			if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/csv" || rec.Body.String() != "id,name\n1,demo\n" {
				t.Fatalf("HTTP export = %d %q %q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
			}

			// 3. Mounted MCP on the exact same web.Handler at /mcp (both POST initialize & tools/call).
			initReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, initReq)
			if rec.Code != http.StatusOK || rec.Header().Get("Mcp-Session-Id") == "" {
				t.Fatalf("mounted MCP initialize = %d, sid=%q, body=%s", rec.Code, rec.Header().Get("Mcp-Session-Id"), rec.Body)
			}
			sid := rec.Header().Get("Mcp-Session-Id")

			// Missing MCP reason must fail MCP call while unauthenticated requests fail auth first.
			mcpNoAuth := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"app_job_create","arguments":{"name":"sync","delay":"250ms","unknown":1}}}`))
			mcpNoAuth.Header.Set("Mcp-Session-Id", sid)
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, mcpNoAuth)
			if !strings.Contains(rec.Body.String(), "need login") {
				t.Fatalf("expected auth error before unknown field, got: %s", rec.Body)
			}

			mcpCall := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"app_job_create","arguments":{"name":"sync","delay":"250ms","reason":"audit"}}}`))
			mcpCall.Header.Set("Authorization", "bob")
			mcpCall.Header.Set("Mcp-Session-Id", sid)
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, mcpCall)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `\"delay\":\"500ms\"`) || !strings.Contains(rec.Body.String(), `\"by\":\"bob\"`) {
				t.Fatalf("mounted MCP call failed: %d %s", rec.Code, rec.Body)
			}

			// 4. CLI on the same App (no MCP reason, no HTTP X-Client; supports --dryRun and duration flag).
			cliOut.Reset()
			err = app.Exec(context.Background(), "app", "job", "create", "nightly", "--delay=100ms", "--dryRun", "--token=cli-user")
			if err != nil {
				t.Fatalf("CLI exec failed: %v", err)
			}
			if !strings.Contains(cliOut.String(), `"delay": "200ms"`) || !strings.Contains(cliOut.String(), `"by": "cli-user"`) {
				t.Fatalf("unexpected CLI output: %s", cliOut.String())
			}

			// 5. CLI exit code mapping across categories.
			for _, tc := range []struct {
				args []string
				code int
			}{
				{[]string{"app", "job", "create", "--nope"}, 2},
				{[]string{"unknown", "cmd"}, 2},
				{[]string{"app", "fail", "forbidden"}, 4},
				{[]string{"app", "fail", "missing"}, 5},
			} {
				if err := app.Exec(context.Background(), tc.args...); gowuwu.ExitCode(err) != tc.code {
					t.Errorf("args %v: ExitCode(%v) = %d, want %d", tc.args, err, gowuwu.ExitCode(err), tc.code)
				}
			}

			// 6. Programmatic Command.Call shares core engine & validation, skips channel-only middleware.
			before := authCalls.Load()
			ctx := context.WithValue(context.Background(), authCtxKey{}, callerUser{Name: "queue-worker"})
			out, err := create.Call(ctx, jobIn{Name: "batch", Delay: 50 * time.Millisecond})
			if err != nil || out.Result.By != "queue-worker" || out.Result.Delay != 100*time.Millisecond {
				t.Fatalf("Command.Call = (%+v, %v)", out, err)
			}
			if authCalls.Load() != before+1 {
				t.Fatalf("expected 1 resolver call for Command.Call, got delta %d", authCalls.Load()-before)
			}

			// 7. OpenAPI spec omits MCP-only reason & CLI-only dryRun while keeping HTTP params & 201 cookie.
			spec, err := web.Spec(app)
			if err != nil {
				t.Fatal(err)
			}
			specText := string(spec)
			if !strings.Contains(specText, `"/api/jobs"`) || strings.Contains(specText, `"reason"`) || strings.Contains(specText, `"dryRun"`) {
				t.Fatalf("unexpected OpenAPI spec: %s", specText)
			}
		})
	}
}

func TestIntegrationServeAndGracefulShutdown(t *testing.T) {
	var cliOut bytes.Buffer
	ready := make(chan string, 1)
	app, _, _ := buildIntegrationApp(t, &cliOut, "127.0.0.1:0", false, func(addr string) {
		ready <- addr
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- app.Exec(ctx)
	}()

	var addr string
	select {
	case addr = <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("server never became ready")
	}

	resp, err := http.Get("http://" + addr + "/api/export")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "id,name\n1,demo\n" {
		t.Fatalf("live HTTP export = (%d, %q, %v)", resp.StatusCode, body, err)
	}

	// Verify mounted MCP responds over live TCP socket as well.
	mcpResp, err := http.Post("http://"+addr+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	mcpBody, err := io.ReadAll(mcpResp.Body)
	_ = mcpResp.Body.Close()
	if err != nil || mcpResp.StatusCode != http.StatusOK || !strings.Contains(string(mcpBody), `"result":{}`) {
		t.Fatalf("live mounted MCP ping = (%d, %q, %v)", mcpResp.StatusCode, mcpBody, err)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("Serve returned unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not shut down cleanly")
	}
}

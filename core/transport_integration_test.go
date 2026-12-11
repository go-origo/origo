package core_test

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

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

type integrationApp struct {
	core.Core[integrationApp]
}

type (
	needLogin struct {
		core.Unauthenticated[needLogin]
	}
	deniedRole   struct{ core.Forbidden[deniedRole] }
	missingItem  struct{ core.NotFound[missingItem] }
	badReasonErr struct{ core.Invalid[badReasonErr] }
)

type callerUser struct {
	Name string
}

type authCtxKey struct{}

type tokenInput struct {
	Token string `http:"header=Authorization" cli:"flag=token" mcp:"header=Authorization" ws:"header=Authorization"`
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

func buildIntegrationApp(t *testing.T, cliOut *bytes.Buffer, addr string, mcpFirst bool, onReady func(string)) (*integrationApp, *core.Command[jobIn, jobOut], *atomic.Int64) {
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
	wsSrv := ws.New(ws.Config{})

	var app *integrationApp
	if mcpFirst {
		app = core.New(channel.Key{}, integrationApp{}, wsSrv, mcpSrv, cliSrv, webSrv)
	} else {
		app = core.New(channel.Key{}, integrationApp{}, webSrv, cliSrv, mcpSrv, wsSrv)
	}

	app.Resolver("auth", func(ctx context.Context, in tokenInput) (callerUser, core.Err[needLogin]) {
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
	}, next core.Next) core.NoErrors {
		return next(ctx)
	}
	jobs := app.HTTP("/api").CLI("app").MCP("app").WS("app").
		With(requireAuth).
		WithHTTP(func(ctx context.Context, in struct {
			Client string `http:"header=X-Client"`
		}, next core.Next) core.NoErrors {
			if in.Client != "" {
				httpHits.Add(1)
			}
			return next(ctx)
		}).
		WithCLI(func(ctx context.Context, in struct {
			DryRun bool `json:"dryRun"`
		}, next core.Next) core.NoErrors {
			if in.DryRun {
				cliHits.Add(1)
			}
			return next(ctx)
		}).
		WithMCP(func(ctx context.Context, in struct {
			Reason string `json:"reason" validate:"required"`
		}, next core.Next) core.Err[badReasonErr] {
			if in.Reason == "blocked" {
				return badReasonErr{}
			}
			mcpHits.Add(1)
			return next(ctx)
		}).
		Branch()

	create := jobs.HTTP("POST /jobs").CLI("job create").MCP("job_create").WS("job.create").
		Doc(core.Doc{Summary: "Create a job"}).
		Command(func(_ context.Context, in jobIn) (jobOut, core.NoErrors) {
			return jobOut{
				Status: 201,
				Cookie: &http.Cookie{Name: "last_job", Value: in.Name, Path: "/"},
				Result: jobSummary{Name: in.Name, Delay: in.Delay * 2, By: in.User.Name},
			}, nil
		})

	public := app.HTTP("/api").CLI("app").MCP("app").WS("app").Branch()
	public.HTTP("GET /export").CLI("export").MCP("export").
		Command(func(context.Context, core.NoInput) (exportOut, core.NoErrors) {
			return exportOut{Body: "id,name\n1,demo\n"}, nil
		})

	public.CLI("fail forbidden").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[deniedRole]) {
		return core.NoOutput{}, deniedRole{}
	})
	public.CLI("fail missing").HTTP("GET /missing").MCP("fail_missing").WS("fail.missing").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[missingItem]) {
		return core.NoOutput{}, missingItem{}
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

			req := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(`{"name":"sync","delay":"250ms"}`))
			req.Header.Set("Content-Type", "application/json")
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

			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/export", nil))
			if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/csv" || rec.Body.String() != "id,name\n1,demo\n" {
				t.Fatalf("HTTP export = %d %q %q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
			}

			initReq := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
			initReq.Header.Set("Content-Type", "application/json")
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, initReq)
			if rec.Code != http.StatusOK || rec.Header().Get("Mcp-Session-Id") == "" {
				t.Fatalf("mounted MCP initialize = %d, sid=%q, body=%s", rec.Code, rec.Header().Get("Mcp-Session-Id"), rec.Body)
			}
			sid := rec.Header().Get("Mcp-Session-Id")

			mcpNoAuth := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"app_job_create","arguments":{"name":"sync","delay":"250ms","unknown":1}}}`))
			mcpNoAuth.Header.Set("Content-Type", "application/json")
			mcpNoAuth.Header.Set("Mcp-Session-Id", sid)
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, mcpNoAuth)
			if !strings.Contains(rec.Body.String(), "need login") {
				t.Fatalf("expected auth error before unknown field, got: %s", rec.Body)
			}

			mcpCall := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"app_job_create","arguments":{"name":"sync","delay":"250ms","reason":"audit"}}}`))
			mcpCall.Header.Set("Content-Type", "application/json")
			mcpCall.Header.Set("Authorization", "bob")
			mcpCall.Header.Set("Mcp-Session-Id", sid)
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, mcpCall)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `\"delay\":\"500ms\"`) || !strings.Contains(rec.Body.String(), `\"by\":\"bob\"`) {
				t.Fatalf("mounted MCP call failed: %d %s", rec.Code, rec.Body)
			}

			cliOut.Reset()
			err = app.Exec(context.Background(), "app", "job", "create", "nightly", "--delay=100ms", "--dryRun", "--token=cli-user")
			if err != nil {
				t.Fatalf("CLI exec failed: %v", err)
			}
			if !strings.Contains(cliOut.String(), `"delay": "200ms"`) || !strings.Contains(cliOut.String(), `"by": "cli-user"`) {
				t.Fatalf("unexpected CLI output: %s", cliOut.String())
			}

			for _, tc := range []struct {
				args []string
				code int
			}{
				{[]string{"app", "job", "create", "--nope"}, 2},
				{[]string{"unknown", "cmd"}, 2},
				{[]string{"app", "fail", "forbidden"}, 4},
				{[]string{"app", "fail", "missing"}, 5},
			} {
				if err := app.Exec(context.Background(), tc.args...); core.ExitCode(err) != tc.code {
					t.Errorf("args %v: ExitCode(%v) = %d, want %d", tc.args, err, core.ExitCode(err), tc.code)
				}
			}

			before := authCalls.Load()
			ctx := context.WithValue(context.Background(), authCtxKey{}, callerUser{Name: "queue-worker"})
			out, err := create.Call(ctx, jobIn{Name: "batch", Delay: 50 * time.Millisecond})
			if err != nil || out.Result.By != "queue-worker" || out.Result.Delay != 100*time.Millisecond {
				t.Fatalf("Command.Call = (%+v, %v)", out, err)
			}
			if authCalls.Load() != before+1 {
				t.Fatalf("expected 1 resolver call for Command.Call, got delta %d", authCalls.Load()-before)
			}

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

// TestTransportParity runs the same commands over every transport and checks that outputs
// and failures agree.
func TestTransportParity(t *testing.T) {
	var cliOut bytes.Buffer
	app, create, _ := buildIntegrationApp(t, &cliOut, ":0", false, nil)
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	want := jobSummary{Name: "sync", Delay: 500 * time.Millisecond, By: "ada"}

	post := func(path, sid, body string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "ada")
		if sid != "" {
			req.Header.Set("Mcp-Session-Id", sid)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}
	decode := func(name string, b []byte, v any) {
		t.Helper()
		if err := channel.UnmarshalJSON(b, v); err != nil {
			t.Fatalf("%s: %v: %s", name, err, b)
		}
	}

	outputs := map[string]jobSummary{}
	_, body := post("/api/jobs", "", `{"name":"sync","delay":"250ms"}`)
	var httpOut jobSummary
	decode("HTTP", body, &httpOut)
	outputs["HTTP"] = httpOut

	initResp, _ := post("/mcp", "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	sid := initResp.Header.Get("Mcp-Session-Id")
	_, body = post("/mcp", sid, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"app_job_create","arguments":{"name":"sync","delay":"250ms","reason":"audit"}}}`)
	var mcpOut struct {
		Result struct {
			StructuredContent jobSummary `json:"structuredContent"`
		} `json:"result"`
	}
	decode("MCP", body, &mcpOut)
	outputs["MCP"] = mcpOut.Result.StructuredContent

	sock := dialWS(t, srv.Listener.Addr().String(), "/ws", "ada")
	var wsOut struct {
		Output jobSummary `json:"output"`
	}
	decode("WS", sock.call(t, `{"id":1,"method":"app.job.create","input":{"name":"sync","delay":"250ms"}}`), &wsOut)
	outputs["WS"] = wsOut.Output

	cliOut.Reset()
	if err := app.Exec(context.Background(), "app", "job", "create", "sync", "--delay=250ms", "--token=ada"); err != nil {
		t.Fatal(err)
	}
	var cliRes jobSummary
	decode("CLI", cliOut.Bytes(), &cliRes)
	outputs["CLI"] = cliRes

	out, err := create.Call(context.WithValue(context.Background(), authCtxKey{}, callerUser{Name: "ada"}), jobIn{Name: "sync", Delay: 250 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	outputs["Call"] = out.Result

	for name, got := range outputs {
		if got != want {
			t.Errorf("%s output = %+v, want %+v", name, got, want)
		}
	}

	// A typed failure: every transport reports the category and code that Call returns.
	missing := app.Exec(context.Background(), "app", "fail", "missing")
	pub, ok := errors.AsType[*core.Error](missing)
	if !ok {
		t.Fatalf("CLI failure %v is not a *core.Error", missing)
	}

	resp, body := func() (*http.Response, []byte) {
		r, err := http.Get(srv.URL + "/api/missing")
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return r, b
	}()
	var problem struct {
		Code string `json:"code"`
	}
	decode("HTTP failure", body, &problem)
	if resp.StatusCode != http.StatusNotFound || problem.Code != pub.Code {
		t.Errorf("HTTP failure = %d %q, want 404 %q", resp.StatusCode, problem.Code, pub.Code)
	}

	var wsErr struct {
		Error struct {
			Category core.Category `json:"category"`
			Code     string        `json:"code"`
		} `json:"error"`
	}
	decode("WS failure", sock.call(t, `{"id":2,"method":"app.fail.missing"}`), &wsErr)
	if wsErr.Error.Category != pub.Category || wsErr.Error.Code != pub.Code {
		t.Errorf("WS failure = %+v, want %s/%s", wsErr.Error, pub.Category, pub.Code)
	}

	_, body = post("/mcp", sid, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"app_fail_missing","arguments":{}}}`)
	var mcpErr struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	decode("MCP failure", body, &mcpErr)
	if !mcpErr.Result.IsError || len(mcpErr.Result.Content) != 1 || mcpErr.Result.Content[0].Text != pub.Message {
		t.Errorf("MCP failure = %+v, want isError with %q", mcpErr.Result, pub.Message)
	}
	if core.ExitCode(missing) != 5 || pub.Category != core.CategoryNotFound {
		t.Errorf("CLI failure = exit %d, category %s", core.ExitCode(missing), pub.Category)
	}
}

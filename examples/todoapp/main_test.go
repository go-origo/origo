package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/examples/todoapp/app"
	"github.com/go-origo/origo/examples/todoapp/auth"
	"github.com/go-origo/origo/examples/todoapp/config"
	"github.com/go-origo/origo/examples/todoapp/routes"
	"github.com/go-origo/origo/examples/todoapp/todos"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

func init() { slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil))) }

var errLost = errors.New("secret: the db is lost")

type testApp struct {
	*app.App
	t     *testing.T
	out   *bytes.Buffer
	found *atomic.Int64
}

// newApp creates and builds the app with origo.New.
func newApp(authConfig auth.Config, cfg origo.Config, register func(*app.App)) (*app.App, error) {
	return origo.New(origo.Options[app.App]{
		Config:    cfg,
		Configure: func(cfg *origo.Config, _ *origo.Env) { *origo.Section[auth.Config](cfg) = authConfig },
		Routes:    register,
	})
}

func newTestApp(t *testing.T, register func(*app.App)) *testApp {
	t.Helper()
	x := &testApp{t: t, out: &bytes.Buffer{}, found: &atomic.Int64{}}
	a, err := newApp(auth.Config{FindUser: func(ctx context.Context, token string) (auth.User, error) {
		x.found.Add(1)
		if token == "lost" {
			return auth.User{}, errLost
		}
		if strings.HasPrefix(token, "user-") { // TestManyUsers
			return auth.User{Name: token}, nil
		}
		return config.FindUser(ctx, token)
	}}, origo.Config{
		Channels: []core.Channel{
			web.New(web.Config{Title: "Todos", Version: "test"}),
			cli.New(cli.Config{Out: x.out}),
			mcp.New(mcp.Config{Path: "/mcp", Name: "todoapp", Version: "test"}),
			cron.New(cron.Config{}),
			ws.New(ws.Config{}),
		},
	}, register)
	if err != nil {
		t.Fatal(err)
	}
	x.App = a
	return x
}

func (x *testApp) http(method, path, token, body string) string {
	x.t.Helper()
	w := x.response(method, path, token, body)
	return strings.TrimSpace(fmt.Sprint(w.Code, " ", w.Body))
}

func (x *testApp) response(method, path, token, body string) *httptest.ResponseRecorder {
	x.t.Helper()
	h, err := web.Handler(x)
	if err != nil {
		x.t.Fatal(err)
	}
	return serve(h, method, path, token, body)
}

func serve(h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		r.Header.Set("Authorization", token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func (x *testApp) cli(args ...string) string {
	x.out.Reset()
	if err := x.Exec(context.Background(), args...); err != nil {
		return "error: " + err.Error()
	}
	return strings.Join(strings.Fields(x.out.String()), " ")
}

func (x *testApp) tool(name, token, args string) string {
	x.t.Helper()
	h, err := mcp.Handler(x)
	if err != nil {
		x.t.Fatal(err)
	}
	return serve(h, "POST", "/", token, call(name, args)).Body.String()
}

func call(name, args string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args)
}

func has(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("got  %s\nwant %s", got, w)
		}
	}
}

func hasNot(t *testing.T, got string, bad ...string) {
	t.Helper()
	for _, b := range bad {
		if strings.Contains(got, b) {
			t.Errorf("got %s\nwith  %s", got, b)
		}
	}
}

func TestChainsAndBranches(t *testing.T) {
	ok := func(context.Context, core.NoInput) (string, core.NoErrors) { return "ok", nil }
	x := newTestApp(t, func(a *app.App) {
		admin := a.HTTP("/admin").CLI("admin").MCP("admin").WithAuth().Branch()
		admin.HTTP("GET /http").Command(ok)
		admin.WithRole("admin").HTTP("GET /role").Command(ok)
		admin.HTTP("GET /after").Command(ok)
		users := admin.HTTP("/users").CLI("users").Branch()
		users.HTTP("GET /all").CLI("all").MCP("all").Command(ok)
		a.Public().WithOps(1).HTTP("GET /ops-first").Command(ok)
		a.Public().HTTP("GET /ops-last").WithOps(1).Command(ok)
		a.Public().HTTP("GET /public").Command(ok)
	})

	has(t, x.http("GET", "/public", "", ""), "200")
	has(t, x.http("GET", "/admin/http", "", ""), "401")
	has(t, x.http("GET", "/admin/role", "ada", ""), "403")
	has(t, x.http("GET", "/admin/after", "ada", ""), "200")
	has(t, x.http("GET", "/admin/users/all", "", ""), "401")
	has(t, x.http("GET", "/admin/users/all", "ada", ""), "200")
	has(t, x.cli("admin", "users", "all", "--authorization=ada"), "ok")
	has(t, x.cli("admin"), "unknown command")
	has(t, x.tool("admin_all", "ada", "{}"), "ok")
	has(t, x.tool("admin", "ada", "{}"), "unknown tool")
	for _, path := range []string{"/ops-first", "/ops-last"} {
		has(t, x.http("GET", path, "", ""), "200")
		w := x.response("GET", path, "", "")
		has(t, fmt.Sprint(w.Code, w.Header(), w.Body), "429", "Retry-After:[60]", `"max":1`)
	}
}

type reason struct {
	Reason string `json:"reason" validate:"required"`
}

type moveInput struct {
	TeamID int `json:"teamId"`
}

func TestSharedInput(t *testing.T) {
	var checked []int
	team := func(ctx context.Context, in moveInput, next core.Next) core.NoErrors {
		checked = append(checked, in.TeamID)
		return next(ctx)
	}
	why := func(ctx context.Context, _ reason, next core.Next) core.NoErrors { return next(ctx) }
	var move *core.Command[moveInput, int]
	x := newTestApp(t, func(a *app.App) {
		move = a.WithAuth().With(team).With(why).HTTP("POST /move").CLI("move").MCP("move").
			Command(func(_ context.Context, in moveInput) (int, core.NoErrors) { return in.TeamID, nil })
	})
	has(t, x.http("POST", "/move", "ada", `{"teamId":7,"reason":"x"}`), "200 7")
	has(t, x.http("POST", "/move", "ada", `{"teamId":7}`), "400", `"field":"reason"`)
	has(t, x.http("POST", "/move", "ada", `{"teamId":7,"reason":"x","teamId":8}`), "400")
	has(t, x.http("POST", "/move", "ada", `{"teamId":7,"reason":"x","TeamID":8}`), "400", "is not a known field")
	has(t, x.cli("move", "--teamId=7", "--reason=x", "--authorization=ada"), "7")
	has(t, x.tool("move", "ada", `{"teamId":7,"reason":"x"}`), `"text":"7"`)
	ctx := core.WithInput(auth.WithUser(context.Background(), auth.User{Name: "ada"}), reason{"x"})
	ctx = core.WithInput(ctx, moveInput{8})
	if out, err := move.Call(ctx, moveInput{7}); out != 7 || err != nil {
		t.Error(out, err)
	}
	for _, id := range checked {
		if id != 7 {
			t.Error("the middleware checked", id)
		}
	}
}

type (
	badReason struct{ core.Invalid[badReason] }
	mcpTag    struct{ Value string }
	mcpMeta   struct {
		Tag mcpTag `ext:"mcp_tag"`
	}
	cliDryRun struct {
		DryRun bool `json:"dryRun"`
	}
	httpHeader struct {
		Client string `http:"header=X-Client"`
	}
)

func TestChannelMiddleware(t *testing.T) {
	var mcpResolved atomic.Int64
	var seenReasons []string
	var seenClients []string
	var seenDryRuns []bool
	needsReason := func(ctx context.Context, in struct {
		Reason string `json:"reason" validate:"required"`
		mcpMeta
	}, next core.Next) core.Err[badReason] {
		if in.Reason == "bad" {
			return badReason{}
		}
		seenReasons = append(seenReasons, in.Reason+":"+in.Tag.Value)
		return next(ctx)
	}
	trackHTTP := func(ctx context.Context, in httpHeader, next core.Next) core.NoErrors {
		seenClients = append(seenClients, in.Client)
		return next(ctx)
	}
	trackCLI := func(ctx context.Context, in cliDryRun, next core.Next) core.NoErrors {
		seenDryRuns = append(seenDryRuns, in.DryRun)
		return next(ctx)
	}

	svc := &todos.Service{}
	var create *core.Command[todos.NewTodo, todos.Created]
	x := newTestApp(t, func(a *app.App) {
		a.Resolver("mcp_tag", func(context.Context, core.NoInput) (mcpTag, core.NoErrors) {
			mcpResolved.Add(1)
			return mcpTag{"from-mcp"}, nil
		})
		api := a.HTTP("/v1").
			WithHTTP(trackHTTP).
			WithCLI(trackCLI).
			WithMCP(needsReason).
			Branch()
		create = api.HTTP("POST /todos").CLI("todo create").MCP("todo_create").Command(svc.Create)
		api.HTTP("GET /health").Public().Command(func(context.Context, core.NoInput) (string, core.NoErrors) { return "ok", nil })
	})

	has(t, x.http("POST", "/v1/todos", "ada", `{"title":"FromHTTP"}`), "201", `"title":"FromHTTP"`)
	has(t, x.http("POST", "/v1/todos", "ada", `{"title":"Bad","reason":"x"}`), "400", "is not a known field")
	has(t, x.http("GET", "/v1/health", "", ""), "200", `"ok"`)

	has(t, x.cli("todo", "create", "FromCLI", "--dryRun", "--authorization=ada"), `"title": "FromCLI"`)
	has(t, x.cli("todo", "create", "Nope", "--reason=x", "--authorization=ada"), "unknown flag --reason")
	help := x.cli("--help")
	has(t, help, "--dryRun")
	hasNot(t, help, "--reason")

	if out, err := create.Call(auth.WithUser(context.Background(), auth.User{Name: "ada"}), todos.NewTodo{Title: "FromCall"}); err != nil || out.Title != "FromCall" {
		t.Fatalf("Call failed: %+v, %v", out, err)
	}

	if n := mcpResolved.Load(); n != 0 {
		t.Fatalf("mcp_tag resolver ran %d times outside MCP", n)
	}

	has(t, x.tool("todo_create", "ada", `{"title":"NoReason"}`), `"isError":true`, "reason: is required")
	has(t, x.tool("todo_create", "ada", `{"title":"BadReason","reason":"bad"}`), `"isError":true`, "bad reason")
	has(t, x.tool("todo_create", "ada", `{"title":"FromMCP","reason":"audit"}`), `"isError":false`, `\"title\":\"FromMCP\"`)
	if n := mcpResolved.Load(); n != 3 {
		t.Fatalf("mcp_tag resolver ran %d times, want 3", n)
	}
	if len(seenReasons) != 1 || seenReasons[0] != "audit:from-mcp" {
		t.Errorf("seenReasons = %v", seenReasons)
	}
	if len(seenDryRuns) != 1 || !seenDryRuns[0] {
		t.Errorf("seenDryRuns = %v", seenDryRuns)
	}
	if len(seenClients) != 3 {
		t.Errorf("seenClients = %v", seenClients)
	}

	spec, err := web.Spec(x)
	if err != nil {
		t.Fatal(err)
	}
	has(t, string(spec), `"X-Client"`)
	hasNot(t, string(spec), `"reason"`, `"dryRun"`, `"bad_reason"`)

	h, err := mcp.Handler(x)
	if err != nil {
		t.Fatal(err)
	}
	list := serve(h, "POST", "/", "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`).Body.String()
	has(t, list, `"reason"`, `"required":["reason","title"]`)
	hasNot(t, list, `"dryRun"`, `"X-Client"`)
}

func TestLazyStartupSkippedOnHelpAndSpec(t *testing.T) {
	var initCalls atomic.Int64
	audit := core.NewLazy(func(context.Context) (string, error) {
		initCalls.Add(1)
		return "ready", nil
	}, nil)
	svc := &todos.Service{Audit: audit}
	var out bytes.Buffer
	a, err := newApp(auth.Config{FindUser: config.FindUser}, origo.Config{
		Channels: []core.Channel{
			web.New(web.Config{Title: "Todos", Version: "test"}),
			cli.New(cli.Config{Out: &out}),
			mcp.New(mcp.Config{Path: "/mcp", Name: "todoapp", Version: "test"}),
			cron.New(cron.Config{}),
			ws.New(ws.Config{}),
		},
	}, func(a *app.App) {
		routes.Register(a, svc)
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := a.Exec(context.Background(), "--help"); err != nil {
		t.Fatal(err)
	}
	if _, err := web.Spec(a); err != nil {
		t.Fatal(err)
	}
	if got := initCalls.Load(); got != 0 {
		t.Fatalf("lazy initializer ran %d times during help/spec, want 0", got)
	}

	h, err := web.Handler(a)
	if err != nil {
		t.Fatal(err)
	}
	rec := serve(h, "POST", "/v1/todos", "ada", `{"title":"LazyItem"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d: %s", rec.Code, rec.Body.String())
	}
	if got := initCalls.Load(); got != 1 {
		t.Fatalf("lazy initializer ran %d times after command, want 1", got)
	}
	_ = audit.Close()
}

func TestNewFeaturesShowcase(t *testing.T) {
	svc := &todos.Service{}
	var out bytes.Buffer
	var errOut bytes.Buffer
	inBuf := strings.NewReader("n\n")
	a, err := newApp(auth.Config{FindUser: config.FindUser}, origo.Config{
		Name: "Todos", Version: config.Version,
		Channels: []core.Channel{
			web.New(web.Config{Docs: &web.DocsConfig{}}),
			cli.New(cli.Config{In: inBuf, Out: &out, Err: &errOut}),
			mcp.New(mcp.Config{
				Path:      "/mcp",
				Name:      "todoapp",
				Resources: config.MCPResources(svc, config.Version),
				Prompts:   config.MCPPrompts(),
			}),
			cron.New(cron.Config{}),
			ws.New(ws.Config{}),
		},
	}, func(a *app.App) {
		routes.Register(a, svc)
	})
	if err != nil {
		t.Fatal(err)
	}

	h, err := web.Handler(a)
	if err != nil {
		t.Fatal(err)
	}
	rec := serve(h, "GET", "/healthz", "", "")
	if rec.Code != http.StatusOK || rec.Body.String() != "ok\n" {
		t.Fatalf("/healthz = (%d, %q)", rec.Code, rec.Body.String())
	}
	spec, err := web.Spec(a)
	if err != nil {
		t.Fatal(err)
	}
	hasNot(t, string(spec), `"/healthz"`)
	has(t, string(spec), `"operationId":"summarizeTodos"`)

	rec = serve(h, "POST", "/v1/todos", "ada", `{"title":"Showcase"}`)
	if got := rec.Header().Get("X-Command"); got != "POST /v1/todos" {
		t.Fatalf("X-Command = %q, want %q", got, "POST /v1/todos")
	}

	if err := a.Exec(context.Background(), "todo", "summary"); err != nil {
		t.Fatal(err)
	}
	has(t, out.String(), "Version: 0.4.0", "Todos:   1")

	err = a.Exec(context.Background(), "admin", "delete-all", "--authorization=root")
	if core.ExitCode(err) != 2 || !strings.Contains(errOut.String(), "Delete all todos?") {
		t.Fatalf("declined delete-all = (%v, prompt=%q)", err, errOut.String())
	}
	if err := a.Exec(context.Background(), "admin", "delete-all", "--authorization=root", "--yes"); err != nil {
		t.Fatalf("delete-all --yes = %v", err)
	}

	var cronCmd *core.Info
	for _, c := range a.Commands() {
		if c.Address("cron") == "@every 1h" {
			cronCmd = c
			break
		}
	}
	if cronCmd == nil {
		t.Fatal("missing @every 1h cron command")
	}
	if err := cron.Trigger(context.Background(), a, cronCmd); err != nil {
		t.Fatal(err)
	}
	if svc.SweepCount() != 1 {
		t.Fatalf("SweepCount = %d, want 1", svc.SweepCount())
	}

	sumTool := serve(h, "POST", "/mcp", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"todo_summary","arguments":{}}}`).Body.String()
	has(t, sumTool, `"structuredContent":{"version":"0.4.0","count":0}`)

	statusRes := serve(h, "GET", "/v1/ops/status", "", "").Body.String()
	has(t, statusRes, `"version":"0.4.0"`, `"sweeps":1`, `"auditInitialized":false`)

	sweepRes := serve(h, "POST", "/v1/admin/sweep", "root", `{}`).Body.String()
	has(t, sweepRes, `"sweeps":2`)

	relBad := serve(h, "POST", "/v1/release", "ada", `{"version":"1.2.3","confirmVersion":"1.2.4","tags":["a","a"]}`)
	if relBad.Code != http.StatusBadRequest {
		t.Fatalf("invalid release status = %d: %s", relBad.Code, relBad.Body.String())
	}
	relOK := serve(h, "POST", "/v1/release", "ada", `{"version":"1.2.3","confirmVersion":"1.2.3","channel":"stable","slug":"v1-launch","color":"#38bdf8","host":"api.example.com","bindIp":"127.0.0.1","network":"10.0.0.0/8","releaseAt":"2026-12-05T12:00:00Z","contactPhone":"+14155552671","tags":["go","api"],"minReplicas":2,"maxReplicas":4}`)
	if relOK.Code != http.StatusOK {
		t.Fatalf("valid release status = %d: %s", relOK.Code, relOK.Body.String())
	}

	resRead := serve(h, "POST", "/mcp", "", `{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"todo://summary"}}`).Body.String()
	has(t, resRead, `"uri":"todo://summary"`, `\"version\":\"0.4.0\"`)

	statusRead := serve(h, "POST", "/mcp", "", `{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"todo://status"}}`).Body.String()
	has(t, statusRead, `"uri":"todo://status"`, `\"sweeps\":2`)

	promptGet := serve(h, "POST", "/mcp", "", `{"jsonrpc":"2.0","id":3,"method":"prompts/get","params":{"name":"plan_todos","arguments":{"focus":"urgent"}}}`).Body.String()
	has(t, promptGet, "urgent")
}

func TestInvalidTokenIs401(t *testing.T) {
	x := newTestApp(t, func(a *app.App) {
		routes.Register(a, &todos.Service{})
	})
	got := x.http("GET", "/v1/me", "mallory", "")
	has(t, got, "401", `"code":"invalid_token"`)
	hasNot(t, got, "mallory")
	has(t, x.tool("me", "mallory", "{}"), `"isError":true`, "invalid token")

	t.Setenv("TODOAPP_USER_TOKEN", "s3cret") // the demo default "ada" stops working
	has(t, x.http("GET", "/v1/me", "ada", ""), "401")
	has(t, x.http("GET", "/v1/me", "s3cret", ""), "200", `"name":"ada"`)
}

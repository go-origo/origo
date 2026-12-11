package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
)

type node struct {
	Name string `json:"name"`
	Next *node  `json:"next,omitempty"`
}

type echoIn struct {
	Name  string        `json:"name" validate:"required,min=2"`
	Wait  time.Duration `json:"wait"`
	Tree  *node         `json:"tree"`
	Token string        `mcp:"header=X-Token"`
}

type echoOut struct {
	Hello string        `json:"hello"`
	Wait  time.Duration `json:"wait"`
	Token string        `json:"token"`
}

type thingMissing struct{ core.NotFound[thingMissing] }

func echo(_ context.Context, in echoIn) (echoOut, core.NoErrors) {
	return echoOut{"hello " + in.Name, in.Wait * 2, in.Token}, nil
}

func missing(context.Context, core.NoInput) (core.NoOutput, core.Err[thingMissing]) {
	return core.NoOutput{}, thingMissing{}
}

func noop(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func newApp(t testing.TB, cfg mcp.Config) (*core.App, *mcp.Server) {
	t.Helper()
	srv := mcp.New(cfg)
	app := core.New(channel.Key{}, core.App{}, srv)
	app.MCP("zeta_noop").Command(noop)
	app.MCP("echo").Doc(core.Doc{Summary: "Say hello"}).Command(echo)
	app.MCP("missing").Command(missing)
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	return app, srv
}

func httpServer(t testing.TB, cfg mcp.Config) http.Handler {
	t.Helper()
	app, _ := newApp(t, cfg)
	h, err := mcp.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func post(h http.Handler, body string, headers ...string) *httptest.ResponseRecorder {
	return do(h, http.MethodPost, body, headers...)
}

func do(h http.Handler, method, body string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://localhost/mcp", strings.NewReader(body))
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i < len(headers); i += 2 {
		if strings.EqualFold(headers[i], "Host") {
			r.Host = headers[i+1]
			continue
		}
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

type rpc struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func parse(t *testing.T, b []byte) rpc {
	t.Helper()
	var r rpc
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatalf("bad response %q: %v", b, err)
	}
	return r
}

func wantCode(t *testing.T, b []byte, code int) {
	t.Helper()
	if r := parse(t, b); r.Error == nil || r.Error.Code != code {
		t.Fatalf("response %s, want error %d", b, code)
	}
}

type toolOut struct {
	IsError bool `json:"isError"`
	Content []struct {
		Type, Text string
	} `json:"content"`
}

func callTool(t *testing.T, b []byte) toolOut {
	t.Helper()
	r := parse(t, b)
	if r.Error != nil {
		t.Fatalf("rpc error: %s", b)
	}
	var out toolOut
	if err := json.Unmarshal(r.Result, &out); err != nil || len(out.Content) != 1 || out.Content[0].Type != "text" {
		t.Fatalf("bad tool result %s: %v", r.Result, err)
	}
	return out
}

const (
	initReq = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
	listReq = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
)

func callReq(name, args string) string {
	return `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
}

func stdio(t *testing.T, cfg mcp.Config, lines ...string) []string {
	t.Helper()
	var out bytes.Buffer
	cfg.In = strings.NewReader(strings.Join(lines, "\n") + "\n")
	cfg.Out = &out
	_, srv := newApp(t, cfg)
	done, err := srv.Main(channel.Key{}, context.Background(), []string{"mcp"})
	if !done || err != nil {
		t.Fatalf("Main = %v, %v", done, err)
	}
	if out.Len() == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
}

func TestInitializeAndPing(t *testing.T) {
	h := httpServer(t, mcp.Config{Name: "demo", Version: "9.9"})
	w := post(h, initReq)
	if w.Code != 200 || w.Header().Get("Mcp-Session-Id") == "" {
		t.Fatalf("initialize: %d, session %q", w.Code, w.Header().Get("Mcp-Session-Id"))
	}
	var res struct {
		ProtocolVersion string
		Capabilities    map[string]map[string]any
		ServerInfo      struct{ Name, Version string }
	}
	if err := json.Unmarshal(parse(t, w.Body.Bytes()).Result, &res); err != nil {
		t.Fatal(err)
	}
	if res.ProtocolVersion != "2025-03-26" || res.Capabilities["tools"] == nil || res.ServerInfo.Name != "demo" || res.ServerInfo.Version != "9.9" {
		t.Fatalf("initialize result = %+v", res)
	}
	w = post(h, `{"jsonrpc":"2.0","id":"x","method":"ping"}`)
	if r := parse(t, w.Body.Bytes()); string(r.Result) != "{}" || string(r.ID) != `"x"` {
		t.Fatalf("ping = %s", w.Body)
	}
	w = post(httpServer(t, mcp.Config{}), initReq)
	if !strings.Contains(w.Body.String(), `"name":"origo"`) || strings.Contains(w.Body.String(), `"version":""`) {
		t.Fatalf("defaults: %s", w.Body)
	}
}

func TestNotificationsAreSilent(t *testing.T) {
	h := httpServer(t, mcp.Config{})
	for _, body := range []string{
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"anything/at/all"}`,
	} {
		if w := post(h, body); w.Code != http.StatusAccepted || w.Body.Len() != 0 {
			t.Fatalf("%s: %d %q", body, w.Code, w.Body)
		}
	}
	out := stdio(t, mcp.Config{},
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		``, `   `,
		`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if len(out) != 1 || !strings.Contains(out[0], `"id":1`) {
		t.Fatalf("stdio output = %q", out)
	}
}

func TestToolsList(t *testing.T) {
	h := httpServer(t, mcp.Config{})
	first := post(h, listReq).Body.Bytes()
	if !bytes.Equal(first, post(h, listReq).Body.Bytes()) {
		t.Fatal("tools/list is not deterministic")
	}
	var res struct {
		Tools []struct {
			Name, Description string
			InputSchema       struct {
				Type       string
				Required   []string
				Properties map[string]struct{ Type string }
				Defs       map[string]json.RawMessage `json:"$defs"`
			}
		}
	}
	if err := json.Unmarshal(parse(t, first).Result, &res); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	if strings.Join(names, ",") != "echo,missing,zeta_noop" {
		t.Fatalf("tools = %v", names)
	}
	e := res.Tools[0]
	if e.Description != "Say hello" || e.InputSchema.Type != "object" ||
		strings.Join(e.InputSchema.Required, ",") != "name" {
		t.Fatalf("echo = %+v", e)
	}
	if _, ok := e.InputSchema.Properties["wait"]; !ok {
		t.Fatalf("no wait property: %s", first)
	}
	if _, ok := e.InputSchema.Properties["Token"]; ok || len(e.InputSchema.Properties) != 3 {
		t.Fatalf("header field leaked into the schema: %s", first)
	}
	if e.InputSchema.Defs["node"] == nil {
		t.Fatalf("no $defs for the recursive type: %s", first)
	}
	if res.Tools[1].InputSchema.Defs != nil {
		t.Fatalf("empty $defs must be left out: %s", first)
	}
}

func TestToolsCall(t *testing.T) {
	h := httpServer(t, mcp.Config{})

	out := callTool(t, post(h, callReq("echo", `{"name":"bob","wait":"1m30s"}`)).Body.Bytes())
	if out.IsError || out.Content[0].Text != `{"hello":"hello bob","wait":"3m0s","token":""}` {
		t.Fatalf("success = %+v", out)
	}

	out = callTool(t, post(h, callReq("echo", `{"name":"b"}`)).Body.Bytes())
	if !out.IsError || !strings.Contains(out.Content[0].Text, "name") {
		t.Fatalf("validation error = %+v", out)
	}
	out = callTool(t, post(h, callReq("echo", `{"name":"bob","nope":1}`)).Body.Bytes())
	if !out.IsError || !strings.Contains(out.Content[0].Text, "nope") {
		t.Fatalf("unknown argument = %+v", out)
	}
	out = callTool(t, post(h, callReq("echo", `[1]`)).Body.Bytes())
	if !out.IsError {
		t.Fatalf("array arguments = %+v", out)
	}
	out = callTool(t, post(h, callReq("echo", `{"name":"bob","wait":5}`)).Body.Bytes())
	if !out.IsError {
		t.Fatalf("a number is not a duration: %+v", out)
	}

	out = callTool(t, post(h, callReq("missing", `{}`)).Body.Bytes())
	if !out.IsError || !strings.Contains(out.Content[0].Text, "missing") {
		t.Fatalf("business error = %+v", out)
	}

	// NoOutput is an empty text; arguments may be null when nothing is required
	for _, args := range []string{`{}`, `null`} {
		out = callTool(t, post(h, callReq("zeta_noop", args)).Body.Bytes())
		if out.IsError || out.Content[0].Text != "" {
			t.Fatalf("noop(%q) = %+v", args, out)
		}
	}
	out = callTool(t, post(h, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"zeta_noop"}}`).Body.Bytes())
	if out.IsError {
		t.Fatalf("noop without arguments = %+v", out)
	}

	wantCode(t, post(h, callReq("nope", `{}`)).Body.Bytes(), -32602)
	wantCode(t, post(h, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{}}`).Body.Bytes(), -32602)
	wantCode(t, post(h, `{"jsonrpc":"2.0","id":5,"method":"tools/call"}`).Body.Bytes(), -32602)
	wantCode(t, post(h, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":[1]}`).Body.Bytes(), -32602)
}

func TestHeadersOnHTTPAreIgnoredOnStdio(t *testing.T) {
	h := httpServer(t, mcp.Config{})
	out := callTool(t, post(h, callReq("echo", `{"name":"bob"}`), "X-Token", "secret").Body.Bytes())
	if !strings.Contains(out.Content[0].Text, `"token":"secret"`) {
		t.Fatalf("http header = %+v", out)
	}
	out = callTool(t, post(h, callReq("echo", `{"name":"bob","Token":"forged"}`)).Body.Bytes())
	if !out.IsError {
		t.Fatalf("forged argument = %+v", out)
	}
	lines := stdio(t, mcp.Config{}, callReq("echo", `{"name":"bob"}`))
	out = callTool(t, []byte(lines[0]))
	if out.IsError || !strings.Contains(out.Content[0].Text, `"token":""`) {
		t.Fatalf("stdio = %+v", out)
	}
}

func TestJSONRPCErrors(t *testing.T) {
	h := httpServer(t, mcp.Config{})
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{not json`, -32700},
		{``, -32700},
		{`{"jsonrpc":"1.0","id":1,"method":"ping"}`, -32600},
		{`{"id":7,"method":"ping"}`, -32600},
		{`{"jsonrpc":"","id":1,"method":"ping"}`, -32600},
		{`{"jsonrpc":"2.0","id":null,"method":"ping"}`, -32600},
		{`{"jsonrpc":"2.0","id":1.5,"method":"ping"}`, -32600},
		{`{"jsonrpc":"2.0","id":1,"result":null,"error":{"code":-32600,"message":"invalid"}}`, -32600},
		{`{"jsonrpc":"1.0","method":"ping"}`, -32600},
		{`{"jsonrpc":"2.0","id":1}`, -32600},
		{`{"jsonrpc":"2.0","id":{},"method":"ping"}`, -32600},
		{`{"jsonrpc":"2.0","id":1,"method":5}`, -32600},
		{`[]`, -32600},
		{`5`, -32600},
		{`{"jsonrpc":"2.0","id":1,"method":"nope"}`, -32601},
	} {
		w := post(h, tc.body)
		if w.Code != 200 {
			t.Fatalf("%s: status %d", tc.body, w.Code)
		}
		wantCode(t, w.Body.Bytes(), tc.code)
	}
	// invalid or unparseable IDs must return null rather than echoing invalid values
	for _, body := range []string{
		`{"0000000":"000","id":{ }`,
		`{"jsonrpc":"2.0","id":{},"method":"ping"}`,
	} {
		if r := parse(t, post(h, body).Body.Bytes()); string(r.ID) != "null" || r.Error == nil {
			t.Fatalf("%s: id = %s, err = %+v, want id=null and error", body, r.ID, r.Error)
		}
	}
	out := stdio(t, mcp.Config{}, `{bad`, `{"jsonrpc":"3","id":1,"method":"ping"}`, `{"jsonrpc":"2.0","id":1,"method":"nope"}`)
	if len(out) != 3 {
		t.Fatalf("stdio output = %q", out)
	}
	for i, code := range []int{-32700, -32600, -32601} {
		wantCode(t, []byte(out[i]), code)
	}
}

func TestResolverRunsBeforeArguments(t *testing.T) {
	srv := mcp.New(mcp.Config{})
	app := core.New(channel.Key{}, core.App{}, srv)
	app.Resolver("auth", func(_ context.Context, in struct {
		Token string `mcp:"header=Authorization"`
	}) (authedUser, core.Err[authDenied]) {
		if in.Token == "" {
			return "", authDenied{}
		}
		return authedUser(in.Token), nil
	})
	app.MCP("secure_echo").Command(func(_ context.Context, in struct {
		Name string     `json:"name" validate:"required"`
		User authedUser `ext:"auth"`
	}) (string, core.NoErrors) {
		return string(in.User) + ":" + in.Name, nil
	})
	app.MCP("secure_no_input").Command(func(_ context.Context, in struct {
		User authedUser `ext:"auth"`
	}) (string, core.NoErrors) {
		return string(in.User), nil
	})
	h, err := mcp.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range []string{`{"extra":1}`, `[1]`} {
		body := callReq("secure_no_input", args)
		if out := callTool(t, post(h, body).Body.Bytes()); !out.IsError || out.Content[0].Text != "auth denied" {
			t.Fatalf("args %s without auth = %+v", args, out)
		}
		if out := callTool(t, post(h, body, "Authorization", "ada").Body.Bytes()); !out.IsError || out.Content[0].Text == "auth denied" {
			t.Fatalf("args %s with auth = %+v", args, out)
		}
	}
	// Missing auth must be reported before invalid/unknown argument checks.
	for _, args := range []string{`{"name":"bob","evil":1}`, `[1]`, `{}`} {
		out := callTool(t, post(h, callReq("secure_echo", args)).Body.Bytes())
		if !out.IsError || out.Content[0].Text != "auth denied" {
			t.Fatalf("args %s: got %+v, want auth denied", args, out)
		}
	}
	out := callTool(t, post(h, callReq("secure_echo", `{"name":"bob","evil":1}`), "Authorization", "ada").Body.Bytes())
	if !out.IsError || !strings.Contains(out.Content[0].Text, "evil") {
		t.Fatalf("authenticated unknown arg = %+v", out)
	}
	out = callTool(t, post(h, callReq("secure_echo", `{"name":"bob"}`), "Authorization", "ada").Body.Bytes())
	if out.IsError || out.Content[0].Text != `"ada:bob"` {
		t.Fatalf("authenticated success = %+v", out)
	}
}

func TestNoInputArguments(t *testing.T) {
	h := httpServer(t, mcp.Config{})
	for _, args := range []string{`{"extra":1}`, `[]`, `{}`, `null`} {
		res := callTool(t, post(h, callReq("zeta_noop", args)).Body.Bytes())
		if res.IsError != (args != "{}" && args != "null") {
			t.Errorf("args %s = %+v", args, res)
		}
	}
}

func TestAttachTwice(t *testing.T) {
	_, srv := newApp(t, mcp.Config{})
	if err := core.New(channel.Key{}, core.App{}, srv).Build(); err == nil || !strings.Contains(err.Error(), "already attached") {
		t.Fatalf("second Build = %v", err)
	}
}

package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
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
	app := core.New(core.App{}, srv)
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
	r := httptest.NewRequest(method, "/mcp", strings.NewReader(body))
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
	if !strings.Contains(w.Body.String(), `"name":"origo"`) || !strings.Contains(w.Body.String(), `"version":"0.4.0"`) {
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

func TestSessionLifecycle(t *testing.T) {
	h := httpServer(t, mcp.Config{})
	sid := post(h, initReq).Header().Get("Mcp-Session-Id")
	if len(sid) < 16 || sid == post(h, initReq).Header().Get("Mcp-Session-Id") {
		t.Fatalf("weak or repeated session id %q", sid)
	}
	if w := post(h, callReq("zeta_noop", `{}`), "Mcp-Session-Id", sid); w.Code != 200 || parse(t, w.Body.Bytes()).Error != nil {
		t.Fatalf("call with session: %d %s", w.Code, w.Body)
	}
	if w := post(h, callReq("zeta_noop", `{}`), "Mcp-Session-Id", "bogus"); w.Code != http.StatusNotFound {
		t.Fatalf("unknown session = %d", w.Code)
	}
	if w := do(h, http.MethodDelete, ""); w.Code != http.StatusBadRequest {
		t.Fatalf("DELETE without id = %d", w.Code)
	}
	if w := do(h, http.MethodDelete, "", "Mcp-Session-Id", "bogus"); w.Code != http.StatusNotFound {
		t.Fatalf("DELETE unknown = %d", w.Code)
	}
	if w := do(h, http.MethodDelete, "", "Mcp-Session-Id", sid); w.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d", w.Code)
	}
	if w := post(h, callReq("zeta_noop", `{}`), "Mcp-Session-Id", sid); w.Code != http.StatusNotFound {
		t.Fatalf("call after close = %d", w.Code)
	}
	if w := do(h, http.MethodDelete, "", "Mcp-Session-Id", sid); w.Code != http.StatusNotFound {
		t.Fatalf("second DELETE = %d", w.Code)
	}
}

func TestRequireInitialize(t *testing.T) {
	h := httpServer(t, mcp.Config{RequireInitialize: true})
	ping := `{"jsonrpc":"2.0","id":9,"method":"ping"}`
	if w := post(h, ping); w.Code != http.StatusOK || parse(t, w.Body.Bytes()).Error != nil {
		t.Fatalf("ping before initialize = %d, %s", w.Code, w.Body)
	}
	for _, body := range []string{listReq, callReq("zeta_noop", `{}`)} {
		w := post(h, body)
		if w.Code != http.StatusOK {
			t.Fatalf("%s without session = %d", body, w.Code)
		}
		wantCode(t, w.Body.Bytes(), -32002)
	}
	w := post(h, initReq)
	sid := w.Header().Get("Mcp-Session-Id")
	if w.Code != 200 || sid == "" {
		t.Fatalf("initialize = %d", w.Code)
	}
	if w := post(h, listReq, "Mcp-Session-Id", sid); w.Code != 200 || parse(t, w.Body.Bytes()).Error != nil {
		t.Fatalf("tools/list with session = %d %s", w.Code, w.Body)
	}

	out := stdio(t, mcp.Config{RequireInitialize: true}, listReq, callReq("zeta_noop", `{}`), initReq, listReq, callReq("zeta_noop", `{}`))
	if len(out) != 5 {
		t.Fatalf("stdio output = %q", out)
	}
	wantCode(t, []byte(out[0]), -32002)
	wantCode(t, []byte(out[1]), -32002)
	for _, line := range out[2:] {
		if parse(t, []byte(line)).Error != nil {
			t.Fatalf("after initialize: %s", line)
		}
	}
	out = stdio(t, mcp.Config{RequireInitialize: true}, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if parse(t, []byte(out[0])).Error != nil {
		t.Fatalf("ping = %q", out)
	}
}

func TestOrigin(t *testing.T) {
	h := httpServer(t, mcp.Config{AllowedOrigins: []string{"https://app.example.com", "http://Other.Example:8080"}})
	for origin, want := range map[string]int{
		"":                               200,
		"http://localhost:3000":          200,
		"https://localhost":              200,
		"http://127.0.0.1:8080":          200,
		"http://[::1]:8080":              200,
		"https://app.example.com":        200,
		"HTTPS://APP.EXAMPLE.COM":        200,
		"http://other.example:8080":      200,
		"https://evil.example":           403,
		"http://localhost.evil.example":  403,
		"http://127.0.0.1.evil.example":  403,
		"http://app.example.com":         403,
		"https://app.example.com:444":    403,
		"null":                           403,
		"file://localhost":               403,
		"ftp://localhost":                403,
		"http://evil.example#@localhost": 403,
	} {
		hdr := []string{"Host", "localhost:8080"}
		if origin != "" {
			hdr = append(hdr, "Origin", origin)
		}
		if w := post(h, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, hdr...); w.Code != want {
			t.Errorf("Origin %q = %d, want %d", origin, w.Code, want)
		}
	}
	for origin, want := range map[string]int{
		"http://localhost:3000":   http.StatusForbidden,
		"https://API.EXAMPLE.COM": http.StatusOK,
	} {
		w := post(h, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Host", "api.example.com", "Origin", origin)
		if w.Code != want {
			t.Errorf("Origin %q on api.example.com = %d, want %d", origin, w.Code, want)
		}
	}
	if w := do(h, http.MethodDelete, "", "Origin", "https://evil.example", "Mcp-Session-Id", "x"); w.Code != 403 {
		t.Fatalf("DELETE with a bad origin = %d", w.Code)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	h := httpServer(t, mcp.Config{})
	for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodHead, http.MethodOptions} {
		w := do(h, m, "")
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "POST, DELETE" {
			t.Errorf("%s = %d, Allow %q", m, w.Code, w.Header().Get("Allow"))
		}
	}
}

func TestBodyLimit(t *testing.T) {
	h := httpServer(t, mcp.Config{})
	big := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":"` + strings.Repeat("a", 1<<20) + `"}}`
	if w := post(h, big); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("big body = %d", w.Code)
	}
	r := httptest.NewRequest(http.MethodPost, "/mcp", io.NopCloser(errReader{}))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unreadable body = %d", w.Code)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestMountHTTP(t *testing.T) {
	_, srv := newApp(t, mcp.Config{Path: "/mcp"})
	path, h := srv.MountHTTP(channel.Key{})
	if path != "/mcp" || h == nil {
		t.Fatalf("MountHTTP = %q, %v", path, h)
	}
	if w := post(h, listReq); w.Code != 200 || !strings.Contains(w.Body.String(), "echo") {
		t.Fatalf("mounted handler = %d %s", w.Code, w.Body)
	}
	_, srv = newApp(t, mcp.Config{})
	if path, h := srv.MountHTTP(channel.Key{}); path != "" || h != nil {
		t.Fatalf("MountHTTP without Path = %q, %v", path, h)
	}
	var _ channel.HTTPMounter = srv
}

func TestHandlerErrors(t *testing.T) {
	app := core.New(core.App{})
	if _, err := mcp.Handler(app); err == nil {
		t.Fatal("Handler without the mcp channel must fail")
	}
}

func TestMainIgnoresOtherArguments(t *testing.T) {
	_, srv := newApp(t, mcp.Config{})
	for _, args := range [][]string{nil, {"other"}, {"mcp", "x"}} {
		if done, err := srv.Main(channel.Key{}, context.Background(), args); done || err != nil {
			t.Fatalf("Main(%q) = %v, %v", args, done, err)
		}
	}
	if srv.Name() != "mcp" {
		t.Fatalf("Name = %q", srv.Name())
	}
}

type signalWriter chan struct{}

func (w signalWriter) Write(p []byte) (int, error) {
	select {
	case w <- struct{}{}:
	default:
	}
	return len(p), nil
}

type signalReader struct {
	r    io.Reader
	done chan struct{}
}

func (s *signalReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil {
		close(s.done)
	}
	return n, err
}

func TestStdioShutdownOnCancel(t *testing.T) {
	pr, pw := io.Pipe()
	in := &signalReader{r: pr, done: make(chan struct{})}
	out := make(signalWriter, 1)
	_, srv := newApp(t, mcp.Config{In: in, Out: out})
	ctx, cancel := context.WithCancel(context.Background())
	type result struct {
		done bool
		err  error
	}
	res := make(chan result, 1)
	go func() {
		d, err := srv.Main(channel.Key{}, ctx, []string{"mcp"})
		res <- result{d, err}
	}()
	if _, err := pw.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-out:
	case <-time.After(5 * time.Second):
		t.Fatal("no answer")
	}
	cancel() // the pipe is still open and blocked in Read
	select {
	case r := <-res:
		if !r.done || r.err != nil {
			t.Fatalf("Main = %v, %v", r.done, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Main did not return after cancel while In was blocked")
	}
	_ = pw.Close()
	select {
	case <-in.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the reading goroutine leaked after In was closed")
	}
}

func TestStdioEndsAtEOF(t *testing.T) {
	out := stdio(t, mcp.Config{}, initReq, listReq, callReq("echo", `{"name":"bob"}`))
	if len(out) != 3 {
		t.Fatalf("output = %q", out)
	}
	for _, line := range out {
		if strings.ContainsAny(line, "\r") || parse(t, []byte(line)).Error != nil {
			t.Fatalf("bad line %q", line)
		}
	}
}

type authDenied struct {
	core.Unauthenticated[authDenied]
}

type authedUser string

func TestResolverRunsBeforeArguments(t *testing.T) {
	srv := mcp.New(mcp.Config{})
	app := core.New(core.App{}, srv)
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

func TestStdioOversizedLineRecovers(t *testing.T) {
	oversized := `{"jsonrpc":"2.0","id":1,"method":"` + strings.Repeat("x", (1<<20)+64) + `"}`
	ping := `{"jsonrpc":"2.0","id":2,"method":"ping"}`
	out := stdio(t, mcp.Config{}, oversized, ping)
	if len(out) != 2 {
		t.Fatalf("output lines = %d (%q), want 2", len(out), out)
	}
	r1 := parse(t, []byte(out[0]))
	if string(r1.ID) != "null" || r1.Error == nil || r1.Error.Code != -32600 || r1.Error.Message != "request too large" {
		t.Fatalf("oversized response = %+v (id=%s)", r1, r1.ID)
	}
	r2 := parse(t, []byte(out[1]))
	if string(r2.ID) != "2" || r2.Error != nil {
		t.Fatalf("subsequent ping response = %+v (id=%s)", r2, r2.ID)
	}
}

func TestSessionTTLConfig(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := httpServer(t, mcp.Config{SessionTTL: 25 * time.Millisecond})
		w := post(h, initReq)
		sid := w.Header().Get("Mcp-Session-Id")
		if w.Code != http.StatusOK || sid == "" {
			t.Fatalf("initialize = %d %q", w.Code, sid)
		}
		time.Sleep(25*time.Millisecond + time.Nanosecond)
		if w := post(h, `{"jsonrpc":"2.0","id":2,"method":"ping"}`, "Mcp-Session-Id", sid); w.Code != http.StatusNotFound {
			t.Fatalf("after TTL = %d, want 404", w.Code)
		}
	})
}

func TestContentType(t *testing.T) {
	h := httpServer(t, mcp.Config{})
	for contentType, want := range map[string]int{
		"":                                http.StatusUnsupportedMediaType,
		"text/plain":                      http.StatusUnsupportedMediaType,
		"application/json; charset=utf-8": http.StatusOK,
		"application/vnd.example+json":    http.StatusOK,
	} {
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("Content-Type %q = %d, want %d", contentType, w.Code, want)
		}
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
	if err := core.New(core.App{}, srv).Build(); err == nil || !strings.Contains(err.Error(), "already attached") {
		t.Fatalf("second Build = %v", err)
	}
}

package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-origo/origo/mcp"
)

const statelessMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`

// statelessReq is a request of 2026-07-28; params are its members beside _meta.
func statelessReq(method, params string) string {
	if params != "" {
		params += ","
	}
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":%q,"params":{%s%s}}`, method, params, statelessMeta)
}

func statelessHeaders(method, name string) []string {
	h := []string{"MCP-Protocol-Version", "2026-07-28", "Mcp-Method", method}
	if name != "" {
		h = append(h, "Mcp-Name", name)
	}
	return h
}

func statelessConfig() mcp.Config {
	return mcp.Config{
		Name: "demo", Version: "9.9",
		RequireInitialize: true, // only for the versions that have initialize
		Resources: []mcp.Resource{{URI: "mem://a", Name: "a", Read: func(context.Context) ([]mcp.ResourceContent, error) {
			return []mcp.ResourceContent{{Text: "hi"}}, nil
		}}},
		Prompts: []mcp.Prompt{{Name: "p", Get: func(context.Context, map[string]string) (*mcp.PromptResult, error) {
			return &mcp.PromptResult{}, nil
		}}},
	}
}

func TestStatelessRequests(t *testing.T) {
	h := httpServer(t, statelessConfig())
	const (
		result    = `"resultType":"complete","_meta":{"io.modelcontextprotocol/serverInfo":{"name":"demo","version":"9.9"}}`
		cacheable = result + `,"ttlMs":0,"cacheScope":"private"`
	)
	for _, tc := range []struct{ method, name, params, want string }{
		{"server/discover", "", "", `{` + cacheable + `,"supportedVersions":["2026-07-28","2025-11-25","2025-06-18","2025-03-26"],"capabilities":{"tools":{},"resources":{},"prompts":{}}}`},
		{"tools/call", "echo", `"name":"echo","arguments":{"name":"ada"}`, `{` + result + `,"isError":false,"content":[{"type":"text","text":"{\"hello\":\"hello ada\",\"wait\":\"0s\",\"token\":\"\"}"}],"structuredContent":{"hello":"hello ada","wait":"0s","token":""}}`},
		{"resources/list", "", "", `{` + cacheable + `,"resources":[{"uri":"mem://a","name":"a"}]}`},
		{"resources/read", "mem://a", `"uri":"mem://a"`, `{` + cacheable + `,"contents":[{"uri":"mem://a","text":"hi"}]}`},
		{"prompts/list", "", "", `{` + cacheable + `,"prompts":[{"name":"p"}]}`},
		{"prompts/get", "p", `"name":"p"`, `{` + result + `,"messages":[]}`},
	} {
		req := statelessReq(tc.method, tc.params)
		// A session ID means nothing here, not even an unknown one.
		w := post(h, req, append(statelessHeaders(tc.method, tc.name), "Mcp-Session-Id", "bogus")...)
		if w.Code != http.StatusOK || w.Header().Get("Mcp-Session-Id") != "" {
			t.Fatalf("%s: %d, session %q: %s", tc.method, w.Code, w.Header().Get("Mcp-Session-Id"), w.Body)
		}
		line := stdio(t, statelessConfig(), req)
		for where, body := range map[string][]byte{"HTTP": w.Body.Bytes(), "stdio": []byte(line[0])} {
			r := parse(t, body)
			if string(r.ID) != "7" || r.Error != nil || !sameJSON(t, string(r.Result), tc.want) {
				t.Errorf("%s over %s = %s\nwant %s", tc.method, where, body, tc.want)
			}
		}
	}

	var list struct {
		ResultType string
		Tools      []struct{ Name string }
	}
	w := post(h, statelessReq("tools/list", ""), statelessHeaders("tools/list", "")...)
	if err := json.Unmarshal(parse(t, w.Body.Bytes()).Result, &list); err != nil || list.ResultType != "complete" || len(list.Tools) != 3 {
		t.Fatalf("tools/list = %s: %v", w.Body, err)
	}
}

func sameJSON(t *testing.T, a, b string) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal([]byte(a), &x); err != nil {
		t.Fatalf("%s: %v", a, err)
	}
	if err := json.Unmarshal([]byte(b), &y); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	return reflect.DeepEqual(x, y)
}

func TestStatelessErrors(t *testing.T) {
	h := httpServer(t, statelessConfig())
	list, call := statelessReq("tools/list", ""), statelessReq("tools/call", `"name":"echo","arguments":{"name":"ada"}`)
	listHeaders := statelessHeaders("tools/list", "")
	for _, tc := range []struct {
		name, body string
		headers    []string
		status     int
		code       int
	}{
		{"unknown method", statelessReq("nope", ""), statelessHeaders("nope", ""), 404, -32601},
		{"no initialize", statelessReq("initialize", ""), statelessHeaders("initialize", ""), 404, -32601},
		{"no ping", statelessReq("ping", ""), statelessHeaders("ping", ""), 404, -32601},
		{"unknown tool", statelessReq("tools/call", `"name":"x"`), statelessHeaders("tools/call", "x"), 400, -32602},
		{"unknown resource", statelessReq("resources/read", `"uri":"mem://x"`), statelessHeaders("resources/read", "mem://x"), 400, -32602},
		{"no tool name", statelessReq("tools/call", ""), statelessHeaders("tools/call", ""), 400, -32602},
		{"no _meta", listReq, listHeaders, 400, -32602},
		{"no _meta in discover over HTTP", `{"jsonrpc":"2.0","id":1,"method":"server/discover"}`, statelessHeaders("server/discover", ""), 400, -32602},
		{"no capabilities", strings.Replace(list, `,"io.modelcontextprotocol/clientCapabilities":{}`, "", 1), listHeaders, 400, -32602},
		{"capabilities of a wrong type", strings.Replace(list, `lientCapabilities":{}`, `lientCapabilities":1`, 1), listHeaders, 400, -32602},
		{"no version header", list, []string{"Mcp-Method", "tools/list"}, 400, -32020},
		{"other version header", list, []string{"MCP-Protocol-Version", "2025-11-25", "Mcp-Method", "tools/list"}, 400, -32020},
		{"no method header", list, listHeaders[:2], 400, -32020},
		{"other method header", list, statelessHeaders("tools/call", ""), 400, -32020},
		{"no name header", call, statelessHeaders("tools/call", ""), 400, -32020},
		{"other name header", call, statelessHeaders("tools/call", "missing"), 400, -32020},
		{"broken name header", call, statelessHeaders("tools/call", "=?base64?!?="), 400, -32020},
		{"name header with nothing to name", list, statelessHeaders("tools/list", "echo"), 400, -32020},
		{"name header without a name", statelessReq("tools/call", ""), statelessHeaders("tools/call", "echo"), 400, -32020},
		{"unknown method with a name", statelessReq("nope", ""), statelessHeaders("nope", "x"), 404, -32601},
		{"tab in the name header", statelessReq("tools/call", `"name":"a\tb"`), statelessHeaders("tools/call", "a\tb"), 400, -32020},
		{"newer version", strings.Replace(list, "2026-07-28", "2099-01-01", 1), []string{"MCP-Protocol-Version", "2099-01-01"}, 400, -32022},
		{"older unsupported version", listReq, []string{"MCP-Protocol-Version", "2024-11-05"}, 400, -32022},
	} {
		w := post(h, tc.body, tc.headers...)
		if w.Code != tc.status {
			t.Errorf("%s: status %d, want %d: %s", tc.name, w.Code, tc.status, w.Body)
			continue
		}
		wantCode(t, w.Body.Bytes(), tc.code)
	}

	w := post(h, list, "MCP-Protocol-Version", "1900-01-01")
	if want := `"data":{"supported":["2026-07-28","2025-11-25","2025-06-18","2025-03-26"],"requested":"1900-01-01"}`; !strings.Contains(w.Body.String(), want) {
		t.Errorf("unsupported version = %s, want %s", w.Body, want)
	}

	// Every kind of message says no to a version that origo does not speak.
	for _, body := range []string{`[` + listReq + `]`, `{"jsonrpc":"2.0","method":"notifications/x"}`, `{"jsonrpc":"2.0","id":1,"result":{}}`, `{`} {
		w := post(h, body, "MCP-Protocol-Version", "2024-11-05")
		if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), `"id"`) {
			t.Errorf("%s = %d %s", body, w.Code, w.Body)
		}
		wantCode(t, w.Body.Bytes(), -32022)
	}

	// The ID of these can't be read, and this version has no null ID. It has no batches either.
	for body, code := range map[string]int{
		`{`: -32700, `[` + list + `]`: -32600, `{"jsonrpc":"2.0","id":1,"result":{}}`: -32600,
		`{"jsonrpc":"1.0","id":null,"error":{"code":-32600,"message":"x"}}`:             -32600,
		`{"jsonrpc":"2.0","id":null,"result":{},"error":{"code":-32600,"message":"x"}}`: -32600,
	} {
		w := post(h, body, listHeaders...)
		if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), `"id"`) {
			t.Errorf("%s = %d %s", body, w.Code, w.Body)
		}
		wantCode(t, w.Body.Bytes(), code)
	}
	if w := post(h, `[`+list+`]`); len(parseBatch(t, w.Body.Bytes())) != 1 || !strings.Contains(w.Body.String(), "-32600") {
		t.Errorf("a stateless request in a batch = %s", w.Body)
	}

	if w := post(h, `{"jsonrpc":"2.0","method":"notifications/x"}`, listHeaders...); w.Code != http.StatusAccepted || w.Body.Len() != 0 {
		t.Errorf("notification = %d %s", w.Code, w.Body)
	}
}

func TestTwoVersionHeaders(t *testing.T) {
	h := httpServer(t, statelessConfig())
	r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(listReq))
	r.Header = http.Header{"Content-Type": {"application/json"}, "Mcp-Protocol-Version": {"2025-11-25", "2026-07-28"}}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d", w.Code)
	}
	wantCode(t, w.Body.Bytes(), -32020)
}

// TestStatelessEscapedMeta writes the key _meta with an escape, which is the same JSON.
func TestStatelessEscapedMeta(t *testing.T) {
	h := httpServer(t, statelessConfig())
	list := strings.Replace(statelessReq("tools/list", ""), "_meta", `\u005fmeta`, 1)
	if w := post(h, list, statelessHeaders("tools/list", "")...); w.Code != http.StatusOK {
		t.Errorf("over HTTP = %d %s", w.Code, w.Body)
	}
	w := post(h, list)
	wantCode(t, w.Body.Bytes(), -32020)
	if w := post(h, `[`+list+`]`); !strings.Contains(w.Body.String(), "-32600") {
		t.Errorf("in a batch = %s", w.Body)
	}
	if out := stdio(t, statelessConfig(), list); !strings.Contains(out[0], "resultType") {
		t.Errorf("over stdio = %s", out[0])
	}
}

func TestStatelessEncodedName(t *testing.T) {
	h := httpServer(t, statelessConfig())
	call := statelessReq("tools/call", `"name":"echo","arguments":{"name":"ada"}`)
	if w := post(h, call, statelessHeaders("tools/call", "=?base64?ZWNobw==?=")...); w.Code != http.StatusOK {
		t.Fatalf("encoded name = %d %s", w.Code, w.Body)
	}
	// Outside ASCII a name must be encoded.
	read := statelessReq("resources/read", `"uri":"mem://é"`)
	w := post(h, read, statelessHeaders("resources/read", "mem://é")...)
	wantCode(t, w.Body.Bytes(), -32020)
	w = post(h, read, statelessHeaders("resources/read", "=?base64?bWVtOi8vw6k=?=")...)
	wantCode(t, w.Body.Bytes(), -32602) // read, and unknown
}

func TestStdioServesBothKindsOfClient(t *testing.T) {
	out := stdio(t, statelessConfig(),
		statelessReq("server/discover", ""),
		listReq, // refused: discover is not initialize
		strings.Replace(statelessReq("tools/list", ""), "2026-07-28", "2099-01-01", 1),
		`{"jsonrpc":"2.0","id":1,"method":"server/discover"}`,
		initReq,
		listReq,
	)
	if len(out) != 6 {
		t.Fatalf("got %d lines: %q", len(out), out)
	}
	for i, code := range map[int]int{1: -32002, 2: -32022, 3: -32602} {
		wantCode(t, []byte(out[i]), code)
	}
	for _, i := range []int{0, 4, 5} {
		if r := parse(t, []byte(out[i])); r.Error != nil {
			t.Errorf("line %d = %s", i, out[i])
		}
	}
	if strings.Contains(out[5], "resultType") {
		t.Errorf("an older version got the members of the new one: %s", out[5])
	}
}

func TestInitializeVersion(t *testing.T) {
	h := httpServer(t, mcp.Config{})
	for asked, want := range map[string]string{
		"2025-03-26": "2025-03-26", "2025-06-18": "2025-06-18", "2025-11-25": "2025-11-25",
		"2024-11-05": "2025-11-25", "2026-07-28": "2025-11-25",
	} {
		w := post(h, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+asked+`"}}`)
		if !strings.Contains(w.Body.String(), `"protocolVersion":"`+want+`"`) {
			t.Errorf("initialize %s = %s, want %s", asked, w.Body, want)
		}
	}
	for _, version := range []string{"2025-06-18", "2025-11-25"} {
		if w := post(h, listReq, "MCP-Protocol-Version", version); w.Code != http.StatusOK {
			t.Errorf("tools/list with the header %s = %d %s", version, w.Code, w.Body)
		}
	}
}

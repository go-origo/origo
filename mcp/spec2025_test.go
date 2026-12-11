package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
)

func parseBatch(t *testing.T, b []byte) []rpc {
	t.Helper()
	var items []rpc
	if err := json.Unmarshal(b, &items); err != nil {
		t.Fatalf("bad batch response %q: %v", b, err)
	}
	return items
}

func TestJSONRPCBatchesHTTPAndStdio(t *testing.T) {
	h := httpServer(t, mcp.Config{})

	// Empty batch and malformed batch return single JSON-RPC errors.
	for _, tc := range []struct {
		body string
		code int
	}{
		{`[]`, -32600},
		{`  [  ]  `, -32600},
		{`[`, -32700},
		{`[{"jsonrpc":"2.0","id":1,"method":"ping"}`, -32700},
		{`[{"jsonrpc":"2.0","id":1,"method":"ping"}] {}`, -32700},
	} {
		w := post(h, tc.body)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want %d", tc.body, w.Code, http.StatusOK)
		}
		r := parse(t, w.Body.Bytes())
		if string(r.ID) != "null" || r.Error == nil || r.Error.Code != tc.code {
			t.Fatalf("%s: got %s, want code %d with id=null", tc.body, w.Body, tc.code)
		}
	}

	// [1] is a 1-element batch producing a 1-element error array.
	w := post(h, `[1]`)
	if w.Code != http.StatusOK {
		t.Fatalf("[1] status = %d, want %d", w.Code, http.StatusOK)
	}
	singleErrBatch := parseBatch(t, w.Body.Bytes())
	if len(singleErrBatch) != 1 || string(singleErrBatch[0].ID) != "null" ||
		singleErrBatch[0].Error == nil || singleErrBatch[0].Error.Code != -32600 {
		t.Fatalf("[1] batch = %s", w.Body)
	}

	// Mixed batch preserves order and skips notifications and client responses.
	mixed := `[
		{"jsonrpc":"2.0","id":1,"method":"ping"},
		{"jsonrpc":"2.0","method":"notifications/initialized"},
		{"jsonrpc":"2.0","id":99,"result":{"ok":true}},
		42,
		{"jsonrpc":"2.0","id":"call-1","method":"tools/call","params":{"name":"echo","arguments":{"name":"ada"}}},
		{"jsonrpc":"2.0","id":3,"method":"no_such_method"}
	]`
	w = post(h, mixed)
	if w.Code != http.StatusOK {
		t.Fatalf("mixed batch status = %d", w.Code)
	}
	resps := parseBatch(t, w.Body.Bytes())
	if len(resps) != 4 {
		t.Fatalf("mixed batch len = %d (%s), want 4", len(resps), w.Body)
	}
	if string(resps[0].ID) != "1" || string(resps[0].Result) != "{}" {
		t.Fatalf("resp[0] = %+v", resps[0])
	}
	if string(resps[1].ID) != "null" || resps[1].Error == nil || resps[1].Error.Code != -32600 {
		t.Fatalf("resp[1] = %+v", resps[1])
	}
	if string(resps[2].ID) != `"call-1"` || resps[2].Error != nil || !strings.Contains(string(resps[2].Result), "hello ada") {
		t.Fatalf("resp[2] = %+v", resps[2])
	}
	if string(resps[3].ID) != "3" || resps[3].Error == nil || resps[3].Error.Code != -32601 {
		t.Fatalf("resp[3] = %+v", resps[3])
	}

	// Batch of only notifications and client responses yields 202 Accepted on HTTP and nothing on stdio.
	silentBatch := `[{"jsonrpc":"2.0","method":"notifications/initialized"},{"jsonrpc":"2.0","id":2,"result":{}}]`
	w = post(h, silentBatch)
	if w.Code != http.StatusAccepted || w.Body.Len() != 0 {
		t.Fatalf("silent batch HTTP = %d %q, want 202 empty", w.Code, w.Body)
	}
	if lines := stdio(t, mcp.Config{}, silentBatch); len(lines) != 0 {
		t.Fatalf("silent batch stdio = %q, want nil", lines)
	}

	// Stdio handles batches line by line.
	compactMixed := strings.Join(strings.Fields(mixed), "")
	lines := stdio(t, mcp.Config{}, `[]`, `[1]`, compactMixed)
	if len(lines) != 3 {
		t.Fatalf("stdio batch lines = %d (%q), want 3", len(lines), lines)
	}
	wantCode(t, []byte(lines[0]), -32600)
	if b1 := parseBatch(t, []byte(lines[1])); len(b1) != 1 || b1[0].Error == nil || b1[0].Error.Code != -32600 {
		t.Fatalf("stdio [1] = %s", lines[1])
	}
	if b2 := parseBatch(t, []byte(lines[2])); len(b2) != 4 || string(b2[0].ID) != "1" || b2[3].Error.Code != -32601 {
		t.Fatalf("stdio mixed = %s", lines[2])
	}
}

func TestBatchMaxSize(t *testing.T) {
	h := httpServer(t, mcp.Config{})

	makeBatch := func(n int, item string) string {
		items := make([]string, n)
		for i := range n {
			items[i] = fmt.Sprintf(item, i+1)
		}
		return "[" + strings.Join(items, ",") + "]"
	}

	w64 := post(h, makeBatch(64, `{"jsonrpc":"2.0","id":%d,"method":"ping"}`))
	if w64.Code != http.StatusOK {
		t.Fatalf("64-item batch status = %d", w64.Code)
	}
	if resps := parseBatch(t, w64.Body.Bytes()); len(resps) != 64 {
		t.Fatalf("64-item batch len = %d, want 64", len(resps))
	}

	w65 := post(h, makeBatch(65, `{"jsonrpc":"2.0","id":%d,"method":"ping"}`))
	if w65.Code != http.StatusOK {
		t.Fatalf("65-item batch status = %d", w65.Code)
	}
	wantCode(t, w65.Body.Bytes(), -32600)

	// 65 notifications must also be rejected rather than accepted as 202.
	w65Notif := post(h, makeBatch(65, `{"jsonrpc":"2.0","method":"n/%d"}`))
	if w65Notif.Code != http.StatusOK {
		t.Fatalf("65-notif batch status = %d", w65Notif.Code)
	}
	wantCode(t, w65Notif.Body.Bytes(), -32600)
}

func TestClientResponsesAccepted(t *testing.T) {
	h := httpServer(t, mcp.Config{})
	valid := []string{
		`{"jsonrpc":"2.0","id":1,"result":{}}`,
		`{"jsonrpc":"2.0","id":"req-1","result":{"roots":[]}}`,
		`{"jsonrpc":"2.0","id":2,"result":null}`,
		`{"jsonrpc":"2.0","id":3,"result":true}`,
		`{"jsonrpc":"2.0","id":4,"error":{"code":-32601,"message":"not found"}}`,
		`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"parse error"}}`,
		`[{"jsonrpc":"2.0","id":5,"result":{}},{"jsonrpc":"2.0","id":6,"error":{"code":-1,"message":"err"}}]`,
	}
	for _, body := range valid {
		w := post(h, body)
		if w.Code != http.StatusAccepted || w.Body.Len() != 0 {
			t.Fatalf("HTTP %s = %d %q, want 202 empty", body, w.Code, w.Body)
		}
		if lines := stdio(t, mcp.Config{}, body); len(lines) != 0 {
			t.Fatalf("stdio %s = %q, want silent", body, lines)
		}
	}

	invalid := []string{
		`{"jsonrpc":"2.0","result":{}}`,
		`{"jsonrpc":"2.0","id":{},"result":{}}`,
		`{"jsonrpc":"1.0","id":1,"result":{}}`,
		`{"jsonrpc":"2.0","id":1}`,
		`{"jsonrpc":"2.0","id":"   ","method":""}`,
	}
	for _, body := range invalid {
		w := post(h, body)
		if w.Code != http.StatusOK {
			t.Fatalf("invalid %s status = %d, want 200", body, w.Code)
		}
		wantCode(t, w.Body.Bytes(), -32600)
	}
}

func TestStructuredToolOutput(t *testing.T) {
	type nestedItem struct {
		Label string `json:"label"`
	}
	type recursiveOut struct {
		Name  string        `json:"name"`
		Item  nestedItem    `json:"item"`
		Child *recursiveOut `json:"child,omitempty"`
	}
	type anonInput struct {
		Fail bool `json:"fail"`
		Nil  bool `json:"nil"`
	}
	type toolInvalid struct{ core.Invalid[toolInvalid] }

	srv := mcp.New(mcp.Config{})
	app := core.New(channel.Key{}, core.App{}, srv)
	app.MCP("echo_obj").Command(echo)
	app.MCP("tree_obj").Command(func(_ context.Context, in anonInput) (*recursiveOut, core.Err[toolInvalid]) {
		if in.Fail {
			return nil, toolInvalid{}
		}
		if in.Nil {
			return nil, nil
		}
		return &recursiveOut{
			Name:  "root",
			Item:  nestedItem{Label: "a"},
			Child: &recursiveOut{Name: "leaf", Item: nestedItem{Label: "b"}},
		}, nil
	})
	app.MCP("anon_obj").Command(func(context.Context, core.NoInput) (struct {
		Count int `json:"count"`
	}, core.NoErrors) {
		return struct {
			Count int `json:"count"`
		}{Count: 42}, nil
	})
	app.MCP("map_obj").Command(func(context.Context, core.NoInput) (map[string]int, core.NoErrors) {
		return map[string]int{"x": 7}, nil
	})
	app.MCP("text_scalar").Command(func(context.Context, core.NoInput) (string, core.NoErrors) {
		return "plain", nil
	})
	app.MCP("slice_out").Command(func(context.Context, core.NoInput) ([]string, core.NoErrors) {
		return []string{"a"}, nil
	})
	app.MCP("empty_out").Command(noop)

	h, err := mcp.Handler(app)
	if err != nil {
		t.Fatal(err)
	}

	// Verify tools/list outputSchema presence/absence and structure.
	w := post(h, listReq)
	var listRes struct {
		Tools []struct {
			Name         string          `json:"name"`
			OutputSchema json.RawMessage `json:"outputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(parse(t, w.Body.Bytes()).Result, &listRes); err != nil {
		t.Fatal(err)
	}
	schemasByTool := make(map[string]json.RawMessage, len(listRes.Tools))
	for _, tl := range listRes.Tools {
		schemasByTool[tl.Name] = tl.OutputSchema
	}

	for _, name := range []string{"text_scalar", "slice_out", "empty_out", "tree_obj"} {
		if len(schemasByTool[name]) != 0 {
			t.Fatalf("%s unexpectedly has outputSchema: %s", name, schemasByTool[name])
		}
	}
	for _, name := range []string{"echo_obj", "anon_obj", "map_obj"} {
		var s struct {
			Type       string                     `json:"type"`
			Properties map[string]json.RawMessage `json:"properties"`
			Defs       map[string]json.RawMessage `json:"$defs"`
		}
		if err := json.Unmarshal(schemasByTool[name], &s); err != nil || s.Type != "object" {
			t.Fatalf("%s outputSchema = %s (%v), want type=object", name, schemasByTool[name], err)
		}
		if name == "echo_obj" && s.Defs != nil {
			t.Fatalf("echo_obj should omit unused $defs: %s", schemasByTool[name])
		}
	}

	// Verify tools/call populates both content and structuredContent on object success.
	type fullToolOut struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	decodeCall := func(raw []byte) fullToolOut {
		t.Helper()
		var out fullToolOut
		if err := json.Unmarshal(parse(t, raw).Result, &out); err != nil {
			t.Fatalf("bad call result %s: %v", raw, err)
		}
		return out
	}

	echoCall := decodeCall(post(h, callReq("echo_obj", `{"name":"bob","wait":"5s"}`)).Body.Bytes())
	if echoCall.IsError || len(echoCall.Content) != 1 || len(echoCall.StructuredContent) == 0 {
		t.Fatalf("echo_obj call = %+v", echoCall)
	}
	if !bytes.Equal(bytes.TrimSpace(echoCall.StructuredContent), []byte(echoCall.Content[0].Text)) {
		t.Fatalf("structuredContent %s != text %s", echoCall.StructuredContent, echoCall.Content[0].Text)
	}

	anonCall := decodeCall(post(h, callReq("anon_obj", `{}`)).Body.Bytes())
	if anonCall.IsError || string(anonCall.StructuredContent) != `{"count":42}` {
		t.Fatalf("anon_obj call = %+v", anonCall)
	}

	mapCall := decodeCall(post(h, callReq("map_obj", `{}`)).Body.Bytes())
	if mapCall.IsError || string(mapCall.StructuredContent) != `{"x":7}` {
		t.Fatalf("map_obj call = %+v", mapCall)
	}

	treeCall := decodeCall(post(h, callReq("tree_obj", `{}`)).Body.Bytes())
	if treeCall.IsError || !strings.Contains(string(treeCall.StructuredContent), `"name":"root"`) {
		t.Fatalf("non-nil pointer result = %+v", treeCall)
	}

	// Failure, nil pointer output, scalar output, and NoOutput must omit structuredContent.
	errCall := decodeCall(post(h, callReq("tree_obj", `{"fail":true}`)).Body.Bytes())
	if !errCall.IsError || len(errCall.StructuredContent) != 0 {
		t.Fatalf("error call = %+v", errCall)
	}
	nilCall := decodeCall(post(h, callReq("tree_obj", `{"nil":true}`)).Body.Bytes())
	if nilCall.IsError || len(nilCall.StructuredContent) != 0 {
		t.Fatalf("nil ptr call = %+v", nilCall)
	}
	scalarCall := decodeCall(post(h, callReq("text_scalar", `{}`)).Body.Bytes())
	if scalarCall.IsError || len(scalarCall.StructuredContent) != 0 || scalarCall.Content[0].Text != `"plain"` {
		t.Fatalf("scalar call = %+v", scalarCall)
	}
	noopCall := decodeCall(post(h, callReq("empty_out", `{}`)).Body.Bytes())
	if noopCall.IsError || len(noopCall.StructuredContent) != 0 {
		t.Fatalf("noop call = %+v", noopCall)
	}
}

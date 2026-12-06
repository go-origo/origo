package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/origo-go/origo/core"
	"github.com/origo-go/origo/internal/channel"
	"github.com/origo-go/origo/mcp"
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
	app := core.New(core.App{}, srv)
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

func TestResourcesAndPrompts(t *testing.T) {
	cfg := mcp.Config{
		Resources: []mcp.Resource{
			{
				URI:      "mem://z.bin",
				Name:     "Z binary",
				MIMEType: "application/octet-stream",
				Read: func(context.Context) ([]mcp.ResourceContent, error) {
					return []mcp.ResourceContent{{Blob: "AQID"}}, nil
				},
			},
			{
				URI:         "mem://a.txt",
				Name:        "A text",
				Description: "Sample text",
				MIMEType:    "text/plain",
				Read: func(context.Context) ([]mcp.ResourceContent, error) {
					return []mcp.ResourceContent{{Text: "hello"}}, nil
				},
			},
			{
				URI:  "mem://empty.txt",
				Name: "Empty",
				Read: func(context.Context) ([]mcp.ResourceContent, error) {
					return []mcp.ResourceContent{{Text: ""}}, nil
				},
			},
			{
				URI:  "mem://fail",
				Name: "Fails",
				Read: func(context.Context) ([]mcp.ResourceContent, error) {
					return nil, errors.New("secret io error")
				},
			},
			{
				URI:  "mem://both",
				Name: "Both",
				Read: func(context.Context) ([]mcp.ResourceContent, error) {
					return []mcp.ResourceContent{{Text: "x", Blob: "AQ=="}}, nil
				},
			},
		},
		Prompts: []mcp.Prompt{
			{
				Name:        "review",
				Description: "Code review",
				Arguments: []mcp.PromptArgument{
					{Name: "lang", Description: "Language", Required: true},
					{Name: "focus"},
				},
				Get: func(_ context.Context, args map[string]string) (*mcp.PromptResult, error) {
					return &mcp.PromptResult{
						Description: "Review prompt",
						Messages: []mcp.PromptMessage{{
							Role:    "user",
							Content: mcp.PromptContent{Type: "text", Text: "Review " + args["lang"] + " " + args["focus"]},
						}},
					}, nil
				},
			},
			{
				Name: "hello",
				Get: func(_ context.Context, args map[string]string) (*mcp.PromptResult, error) {
					args["mutated"] = "ok"
					return &mcp.PromptResult{}, nil
				},
			},
			{
				Name: "broken",
				Get: func(context.Context, map[string]string) (*mcp.PromptResult, error) {
					return nil, errors.New("prompt boom")
				},
			},
		},
	}

	h := httpServer(t, cfg)

	// initialize advertises resources and prompts capabilities when configured.
	initBody := post(h, initReq).Body.Bytes()
	var initOut struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	if err := json.Unmarshal(parse(t, initBody).Result, &initOut); err != nil {
		t.Fatal(err)
	}
	if initOut.Capabilities["tools"] == nil || initOut.Capabilities["resources"] == nil || initOut.Capabilities["prompts"] == nil {
		t.Fatalf("capabilities = %+v", initOut.Capabilities)
	}

	// Empty config omits resources and prompts capabilities but still serves empty lists.
	emptyH := httpServer(t, mcp.Config{})
	var emptyInit struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	if err := json.Unmarshal(parse(t, post(emptyH, initReq).Body.Bytes()).Result, &emptyInit); err != nil {
		t.Fatal(err)
	}
	if emptyInit.Capabilities["resources"] != nil || emptyInit.Capabilities["prompts"] != nil {
		t.Fatalf("empty config advertised unexpected capabilities: %+v", emptyInit.Capabilities)
	}
	if got := string(parse(t, post(emptyH, `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`).Body.Bytes()).Result); got != `{"resources":[]}` {
		t.Fatalf("empty resources/list = %s", got)
	}
	if got := string(parse(t, post(emptyH, `{"jsonrpc":"2.0","id":1,"method":"prompts/list"}`).Body.Bytes()).Result); got != `{"prompts":[]}` {
		t.Fatalf("empty prompts/list = %s", got)
	}

	// resources/list is sorted by URI and deterministic.
	rList := post(h, `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`).Body.Bytes()
	if !bytes.Equal(rList, post(h, `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`).Body.Bytes()) {
		t.Fatal("resources/list is not deterministic")
	}
	var rl struct {
		Resources []mcp.Resource `json:"resources"`
	}
	if err := json.Unmarshal(parse(t, rList).Result, &rl); err != nil {
		t.Fatal(err)
	}
	if len(rl.Resources) != 5 || rl.Resources[0].URI != "mem://a.txt" || rl.Resources[4].URI != "mem://z.bin" {
		t.Fatalf("resources/list = %+v", rl.Resources)
	}

	// resources/read text, blob, and empty text.
	textRes := parse(t, post(h, `{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"mem://a.txt"}}`).Body.Bytes())
	if textRes.Error != nil || !strings.Contains(string(textRes.Result), `"text":"hello"`) ||
		strings.Contains(string(textRes.Result), `"blob"`) || !strings.Contains(string(textRes.Result), `"mimeType":"text/plain"`) {
		t.Fatalf("text resource = %+v (%s)", textRes.Error, textRes.Result)
	}
	blobRes := parse(t, post(h, `{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"mem://z.bin"}}`).Body.Bytes())
	if blobRes.Error != nil || !strings.Contains(string(blobRes.Result), `"blob":"AQID"`) ||
		strings.Contains(string(blobRes.Result), `"text"`) {
		t.Fatalf("blob resource = %+v (%s)", blobRes.Error, blobRes.Result)
	}
	emptyTextRes := parse(t, post(h, `{"jsonrpc":"2.0","id":4,"method":"resources/read","params":{"uri":"mem://empty.txt"}}`).Body.Bytes())
	if emptyTextRes.Error != nil || !strings.Contains(string(emptyTextRes.Result), `"text":""`) ||
		strings.Contains(string(emptyTextRes.Result), `"blob"`) {
		t.Fatalf("empty text resource = %+v (%s)", emptyTextRes.Error, emptyTextRes.Result)
	}

	// resources/read error cases.
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":5,"method":"resources/read"}`,
		`{"jsonrpc":"2.0","id":5,"method":"resources/read","params":{}}`,
		`{"jsonrpc":"2.0","id":5,"method":"resources/read","params":{"uri":""}}`,
		`{"jsonrpc":"2.0","id":5,"method":"resources/read","params":[1]}`,
	} {
		wantCode(t, post(h, body).Body.Bytes(), -32602)
	}
	wantCode(t, post(h, `{"jsonrpc":"2.0","id":6,"method":"resources/read","params":{"uri":"mem://missing"}}`).Body.Bytes(), -32002)
	failRead := post(h, `{"jsonrpc":"2.0","id":7,"method":"resources/read","params":{"uri":"mem://fail"}}`).Body.Bytes()
	wantCode(t, failRead, -32603)
	if strings.Contains(string(failRead), "secret io error") {
		t.Fatalf("internal error leaked callback message: %s", failRead)
	}
	wantCode(t, post(h, `{"jsonrpc":"2.0","id":8,"method":"resources/read","params":{"uri":"mem://both"}}`).Body.Bytes(), -32603)

	// prompts/list is sorted by Name.
	pList := post(h, `{"jsonrpc":"2.0","id":9,"method":"prompts/list"}`).Body.Bytes()
	var pl struct {
		Prompts []mcp.Prompt `json:"prompts"`
	}
	if err := json.Unmarshal(parse(t, pList).Result, &pl); err != nil {
		t.Fatal(err)
	}
	if len(pl.Prompts) != 3 || pl.Prompts[0].Name != "broken" || pl.Prompts[1].Name != "hello" || pl.Prompts[2].Name != "review" {
		t.Fatalf("prompts/list = %+v", pl.Prompts)
	}

	// prompts/get success cases.
	getRes := parse(t, post(h, `{"jsonrpc":"2.0","id":10,"method":"prompts/get","params":{"name":"review","arguments":{"lang":"go","focus":"races"}}}`).Body.Bytes())
	if getRes.Error != nil {
		t.Fatalf("prompts/get review error = %+v", getRes.Error)
	}
	var pr mcp.PromptResult
	if err := json.Unmarshal(getRes.Result, &pr); err != nil {
		t.Fatal(err)
	}
	if pr.Description != "Review prompt" || len(pr.Messages) != 1 || pr.Messages[0].Role != "user" ||
		pr.Messages[0].Content.Text != "Review go races" {
		t.Fatalf("prompts/get result = %+v", pr)
	}

	// prompts/get without arguments normalizes nil messages to [].
	helloRes := parse(t, post(h, `{"jsonrpc":"2.0","id":11,"method":"prompts/get","params":{"name":"hello"}}`).Body.Bytes())
	if helloRes.Error != nil || string(helloRes.Result) != `{"messages":[]}` {
		t.Fatalf("prompts/get hello = %+v (%s)", helloRes.Error, helloRes.Result)
	}

	// prompts/get error cases.
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":12,"method":"prompts/get"}`,
		`{"jsonrpc":"2.0","id":12,"method":"prompts/get","params":{}}`,
		`{"jsonrpc":"2.0","id":12,"method":"prompts/get","params":{"name":""}}`,
		`{"jsonrpc":"2.0","id":12,"method":"prompts/get","params":{"name":"unknown"}}`,
		`{"jsonrpc":"2.0","id":12,"method":"prompts/get","params":{"name":"review"}}`,
		`{"jsonrpc":"2.0","id":12,"method":"prompts/get","params":{"name":"review","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":12,"method":"prompts/get","params":{"name":"review","arguments":{"lang":""}}}`,
		`{"jsonrpc":"2.0","id":12,"method":"prompts/get","params":{"name":"review","arguments":{"lang":123}}}`,
		`{"jsonrpc":"2.0","id":12,"method":"prompts/get","params":{"name":"review","arguments":["go"]}}`,
	} {
		wantCode(t, post(h, body).Body.Bytes(), -32602)
	}
	wantCode(t, post(h, `{"jsonrpc":"2.0","id":13,"method":"prompts/get","params":{"name":"broken"}}`).Body.Bytes(), -32603)
}

func TestResourcesAndPromptsBuildErrors(t *testing.T) {
	readOK := func(context.Context) ([]mcp.ResourceContent, error) { return nil, nil }
	getOK := func(context.Context, map[string]string) (*mcp.PromptResult, error) {
		return &mcp.PromptResult{}, nil
	}

	for name, cfg := range map[string]mcp.Config{
		"empty resource URI": {Resources: []mcp.Resource{{Name: "x", Read: readOK}}},
		"nil resource Read":  {Resources: []mcp.Resource{{URI: "mem://x", Name: "x"}}},
		"dup resource URI": {Resources: []mcp.Resource{
			{URI: "mem://x", Name: "a", Read: readOK},
			{URI: "mem://x", Name: "b", Read: readOK},
		}},
		"empty prompt Name": {Prompts: []mcp.Prompt{{Get: getOK}}},
		"nil prompt Get":    {Prompts: []mcp.Prompt{{Name: "p"}}},
		"dup prompt Name": {Prompts: []mcp.Prompt{
			{Name: "p", Get: getOK},
			{Name: "p", Get: getOK},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			app := core.New(core.App{}, mcp.New(cfg))
			if err := app.Build(); err == nil {
				t.Fatalf("%s: Build succeeded, want error", name)
			}
		})
	}
}

func TestRequireInitializeBatchesResourcesAndPrompts(t *testing.T) {
	cfg := mcp.Config{
		RequireInitialize: true,
		Resources: []mcp.Resource{{
			URI:  "mem://doc",
			Name: "doc",
			Read: func(context.Context) ([]mcp.ResourceContent, error) {
				return []mcp.ResourceContent{{Text: "ok"}}, nil
			},
		}},
		Prompts: []mcp.Prompt{{
			Name: "p",
			Get: func(context.Context, map[string]string) (*mcp.PromptResult, error) {
				return &mcp.PromptResult{Messages: []mcp.PromptMessage{{
					Role:    "user",
					Content: mcp.PromptContent{Type: "text", Text: "hi"},
				}}}, nil
			},
		}},
	}
	h := httpServer(t, cfg)

	// Single requests without a session return the same JSON-RPC error as batch requests.
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"resources/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"mem://doc"}}`,
		`{"jsonrpc":"2.0","id":3,"method":"prompts/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"prompts/get","params":{"name":"p"}}`,
	} {
		w := post(h, body)
		if w.Code != http.StatusOK {
			t.Fatalf("%s without session = %d", body, w.Code)
		}
		wantCode(t, w.Body.Bytes(), -32002)
	}

	// Uninitialized batch without initialize returns -32002 per guarded item and no session header.
	wNoInit := post(h, `[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","id":2,"method":"resources/list"},{"jsonrpc":"2.0","id":3,"method":"prompts/list"}]`)
	if wNoInit.Code != http.StatusOK || wNoInit.Header().Get("Mcp-Session-Id") != "" {
		t.Fatalf("uninitialized batch = %d, sid=%q", wNoInit.Code, wNoInit.Header().Get("Mcp-Session-Id"))
	}
	noInitResps := parseBatch(t, wNoInit.Body.Bytes())
	if len(noInitResps) != 3 || noInitResps[0].Error != nil ||
		noInitResps[1].Error == nil || noInitResps[1].Error.Code != -32002 ||
		noInitResps[2].Error == nil || noInitResps[2].Error.Code != -32002 {
		t.Fatalf("uninitialized batch responses = %s", wNoInit.Body)
	}

	// Initialize is rejected inside a batch and leaves the session uninitialized.
	wBatchInit := post(h, `[
		{"jsonrpc":"2.0","id":1,"method":"resources/list"},
		`+initReq+`,
		{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"mem://doc"}},
		{"jsonrpc":"2.0","id":3,"method":"prompts/get","params":{"name":"p"}}
	]`)
	sid := wBatchInit.Header().Get("Mcp-Session-Id")
	if wBatchInit.Code != http.StatusOK || sid != "" {
		t.Fatalf("batch initialize = %d, sid=%q, body=%s", wBatchInit.Code, sid, wBatchInit.Body)
	}
	initResps := parseBatch(t, wBatchInit.Body.Bytes())
	if len(initResps) != 4 {
		t.Fatalf("batch init len = %d (%s)", len(initResps), wBatchInit.Body)
	}
	for i, want := range []int{-32002, -32600, -32002, -32002} {
		if e := initResps[i].Error; e == nil || e.Code != want {
			t.Errorf("batch item %d = %+v, want %d", i, e, want)
		}
	}

	sid = post(h, initReq).Header().Get("Mcp-Session-Id")
	if sid == "" {
		t.Fatal("standalone initialize returned no session ID")
	}

	for _, body := range []string{
		`{"jsonrpc":"2.0","id":4,"method":"resources/list"}`,
		`{"jsonrpc":"2.0","id":5,"method":"prompts/list"}`,
	} {
		w := post(h, body, "Mcp-Session-Id", sid)
		if w.Code != http.StatusOK || parse(t, w.Body.Bytes()).Error != nil {
			t.Fatalf("%s with session = %d %s", body, w.Code, w.Body)
		}
	}

	// Stdio enforces RequireInitialize across resources/*, prompts/*, and batches.
	var out bytes.Buffer
	cfg.In = strings.NewReader(strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"resources/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"prompts/get","params":{"name":"p"}}`,
		`[{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"mem://doc"}},` + initReq + `,{"jsonrpc":"2.0","id":4,"method":"prompts/list"}]`,
		`{"jsonrpc":"2.0","id":5,"method":"resources/read","params":{"uri":"mem://doc"}}`,
		initReq,
		`{"jsonrpc":"2.0","id":6,"method":"resources/read","params":{"uri":"mem://doc"}}`,
	}, "\n") + "\n")
	cfg.Out = &out
	srv := mcp.New(cfg)
	app := core.New(core.App{}, srv)
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	done, err := srv.Main(channel.Key{}, context.Background(), []string{"mcp"})
	if !done || err != nil {
		t.Fatalf("Main = %v, %v", done, err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 6 {
		t.Fatalf("stdio lines = %d (%q), want 6", len(lines), out.String())
	}
	wantCode(t, []byte(lines[0]), -32002)
	wantCode(t, []byte(lines[1]), -32002)
	stdioBatch := parseBatch(t, []byte(lines[2]))
	if len(stdioBatch) != 3 {
		t.Fatalf("stdio batch = %s", lines[2])
	}
	for i, want := range []int{-32002, -32600, -32002} {
		if e := stdioBatch[i].Error; e == nil || e.Code != want {
			t.Errorf("stdio batch item %d = %+v, want %d", i, e, want)
		}
	}
	wantCode(t, []byte(lines[3]), -32002)
	if r := parse(t, []byte(lines[5])); r.Error != nil || !strings.Contains(string(r.Result), `"text":"ok"`) {
		t.Fatalf("initialized stdio read = %s", lines[5])
	}
}

func TestCallbackFailureKeepsServing(t *testing.T) {
	cfg := mcp.Config{
		Resources: []mcp.Resource{
			{URI: "mem://panic", Name: "Panic", Read: func(context.Context) ([]mcp.ResourceContent, error) { panic("resource panic") }},
			{URI: "mem://error", Name: "Error", Read: func(context.Context) ([]mcp.ResourceContent, error) { return nil, errors.New("resource error") }},
		},
		Prompts: []mcp.Prompt{
			{Name: "panic", Get: func(context.Context, map[string]string) (*mcp.PromptResult, error) { panic("prompt panic") }},
			{Name: "error", Get: func(context.Context, map[string]string) (*mcp.PromptResult, error) {
				return nil, errors.New("prompt error")
			}},
		},
	}
	batch := `[
        {"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"mem://panic"}},
        {"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"mem://error"}},
        {"jsonrpc":"2.0","id":3,"method":"prompts/get","params":{"name":"panic"}},
        {"jsonrpc":"2.0","id":4,"method":"prompts/get","params":{"name":"error"}},
        {"jsonrpc":"2.0","id":5,"method":"ping"}
    ]`
	ping := `{"jsonrpc":"2.0","id":6,"method":"ping"}`
	h := httpServer(t, cfg)
	lines := stdio(t, cfg, strings.ReplaceAll(batch, "\n", ""), ping)
	if len(lines) != 2 || parse(t, []byte(lines[1])).Error != nil {
		t.Fatalf("stdio replies = %q", lines)
	}
	for _, body := range [][]byte{post(h, batch).Body.Bytes(), []byte(lines[0])} {
		resps := parseBatch(t, body)
		if len(resps) != 5 || resps[4].Error != nil || string(resps[4].Result) != "{}" {
			t.Fatalf("batch = %s", body)
		}
		for _, r := range resps[:4] {
			if r.Error == nil || r.Error.Code != -32603 || r.Error.Message != "internal error" {
				t.Errorf("callback response = %+v, error = %+v", r, r.Error)
			}
		}
	}
}

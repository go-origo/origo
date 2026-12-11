package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
)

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
			app := boot.New(core.App{}, mcp.New(cfg))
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
	app := boot.New(core.App{}, srv)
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

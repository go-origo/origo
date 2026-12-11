package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
)

func FuzzMCPAnswer(f *testing.F) {
	type input struct {
		Name  string        `json:"name" validate:"required"`
		Delay time.Duration `json:"delay"`
	}
	app := core.New(channel.Key{}, core.App{}, mcp.New(mcp.Config{}))
	app.MCP("echo").Command(func(_ context.Context, in input) (string, core.NoErrors) { return in.Name, nil })
	handler, err := mcp.Handler(app)
	if err != nil {
		f.Fatal(err)
	}
	for _, payload := range []string{
		"",
		`null`,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":null,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":"echo-1","method":"tools/call","params":{"name":"echo","arguments":{"name":"Ada","delay":"5ms"}}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"unknown":true}}}`,
		`{"jsonrpc":"2.0","id":1,"method":"unknown"}`,
		`{"0000000":"000","id":{ }`,
		`{"jsonrpc":"2.0","id":{},"method":"ping"}`,
		`[0]`,
		`[{"jsonrpc":"2.0","method":"notifications/initialized"},{"jsonrpc":"2.0","id":1,"result":{}}]`,
	} {
		f.Add([]byte(payload))
	}
	f.Fuzz(func(t *testing.T, payload []byte) {
		req := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if sid := rec.Header().Get("Mcp-Session-Id"); sid != "" {
			// A fuzzer worker reuses the handler across cases. Initialize must not exhaust the session table.
			del := httptest.NewRequest(http.MethodDelete, "http://localhost/mcp", nil)
			del.Header.Set("Mcp-Session-Id", sid)
			closed := httptest.NewRecorder()
			handler.ServeHTTP(closed, del)
			if closed.Code != http.StatusNoContent {
				t.Fatalf("close session = %d: %s", closed.Code, closed.Body)
			}
		}
		if rec.Code == http.StatusAccepted {
			if rec.Body.Len() != 0 {
				t.Fatalf("202 with nonempty body %q", rec.Body)
			}
			return
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("unexpected HTTP status %d: %s", rec.Code, rec.Body)
		}
		body := rec.Body.Bytes()
		if len(body) > 0 && body[0] == '[' {
			var replies []json.RawMessage
			if err := json.Unmarshal(body, &replies); err != nil || len(replies) == 0 {
				t.Fatalf("invalid JSON-RPC batch: %s", body)
			}
			for _, reply := range replies {
				checkFuzzReply(t, reply)
			}
			return
		}
		checkFuzzReply(t, body)
	})
}

func checkFuzzReply(t *testing.T, body []byte) {
	t.Helper()
	var reply struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(body, &reply); err != nil || reply.Version != "2.0" ||
		!validResponseID(reply.ID) || (reply.Result == nil) == (reply.Error == nil) {
		t.Fatalf("invalid JSON-RPC response: %s", body)
	}
	if reply.Error != nil {
		var failure struct {
			Code    *int    `json:"code"`
			Message *string `json:"message"`
		}
		if err := json.Unmarshal(reply.Error, &failure); err != nil || failure.Code == nil || failure.Message == nil {
			t.Fatalf("invalid JSON-RPC error: %s", reply.Error)
		}
	}
}

func validResponseID(id json.RawMessage) bool {
	decoder := json.NewDecoder(bytes.NewReader(id))
	decoder.UseNumber()
	var v any
	if err := decoder.Decode(&v); err != nil {
		return false
	}
	switch v.(type) {
	case nil, string, json.Number:
		return true
	default:
		return false
	}
}

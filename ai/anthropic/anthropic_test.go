package anthropic_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/go-origo/origo/ai"
	"github.com/go-origo/origo/ai/anthropic"
	"github.com/go-origo/origo/ai/internal/providertest"
)

var toolStream = []string{
	`{"type":"message_start","message":{"id":"m","content":[],"usage":{"input_tokens":10,"cache_read_input_tokens":5,"output_tokens":1}}}`,
	`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
	`{"type":"ping"}`,
	`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hm"}}`,
	`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
	`{"type":"content_block_stop","index":0}`,
	`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
	`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Let me "}}`,
	`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"look."}}`,
	`{"type":"content_block_stop","index":1}`,
	`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"t1","name":"lookup","input":{}}}`,
	`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"id\":"}}`,
	`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"7}"}}`,
	`{"type":"content_block_stop","index":2}`,
	`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}`,
	`{"type":"message_stop"}`,
}

func stopped(reason string) []string {
	return []string{`{"type":"message_start","message":{}}`, `{"type":"message_delta","delta":{"stop_reason":"` + reason + `"},"usage":{}}`, `{"type":"message_stop"}`}
}

func url(s *providertest.Server) string { return strings.Replace(s.URL, "://", "://KEY@", 1) }

func TestGenerate(t *testing.T) {
	s := providertest.Serve(t, toolStream, stopped("end_turn"))
	req := providertest.Request("claude-opus-5-5", ai.UserMessage("hi"))
	text, step, err := providertest.Generate(t.Context(), anthropic.Driver, url(s), req)
	if err != nil {
		t.Fatal(err)
	}
	if text != "Let me look." || step.Message.Text != text || step.Finish != ai.FinishToolCalls || step.Usage != (ai.Usage{InputTokens: 15, OutputTokens: 20}) {
		t.Errorf("text = %q, step = %+v", text, step)
	}
	if c := step.Message.Calls; len(c) != 1 || c[0].ID != "t1" || c[0].Name != "lookup" || string(c[0].Input) != `{"id":7}` {
		t.Errorf("calls = %+v", c)
	}
	if h := s.Headers[0]; s.Paths[0] != "/v1/messages" || h.Get("X-Api-Key") != "KEY" || h.Get("Anthropic-Version") == "" {
		t.Errorf("request to %s with %v", s.Paths[0], h)
	}
	body := s.Bodies[0]
	if body["tool_choice"] != nil || body["thinking"] != nil || body["system"] != "Help." || body["stream"] != true {
		t.Errorf("body = %v", body)
	}
	if got, want := providertest.JSON(t, body["output_config"]), `{"format":{"schema":{"additionalProperties":false,"properties":{"id":{"type":"integer"}},"required":["id"],"type":"object"},"type":"json_schema"}}`; got != want {
		t.Errorf("output_config = %s", got)
	}

	// The reasoning goes back unchanged, before the results.
	req.Messages = append(req.Messages, step.Message, ai.Message{Role: ai.RoleTool, Results: []ai.Result{{ID: "t1", Content: "no", IsError: true}, {ID: "t2", Content: "ok"}}})
	if _, step, err = providertest.Generate(t.Context(), anthropic.Driver, url(s), req); err != nil || step.Finish != ai.FinishStop {
		t.Fatal(step, err)
	}
	want := `[{"content":[{"text":"hi","type":"text"}],"role":"user"},` +
		`{"content":[{"signature":"sig","thinking":"hm","type":"thinking"},{"text":"Let me look.","type":"text"},{"id":"t1","input":{"id":7},"name":"lookup","type":"tool_use"}],"role":"assistant"},` +
		`{"content":[{"content":"no","is_error":true,"tool_use_id":"t1","type":"tool_result"},{"content":"ok","is_error":false,"tool_use_id":"t2","type":"tool_result"}],"role":"user"}]`
	if got := providertest.JSON(t, s.Bodies[1]["messages"]); got != want {
		t.Errorf("messages =\n%s\nwant\n%s", got, want)
	}
}

func TestMessagesOfAnotherProvider(t *testing.T) {
	s := providertest.Serve(t, stopped("end_turn"))
	_, _, err := providertest.Generate(t.Context(), anthropic.Driver, url(s), ai.Request{Model: "m", Messages: []ai.Message{
		{Role: ai.RoleAssistant, Text: "a", Calls: []ai.Call{{ID: "1", Name: "lookup", Input: []byte(`"{"`)}}, Native: []byte(`[{"x":1}]`), NativeTo: "openai"},
		{Role: ai.RoleAssistant},
	}})
	want := `[{"content":[{"text":"a","type":"text"},{"id":"1","input":{},"name":"lookup","type":"tool_use"}],"role":"assistant"}]`
	if got := providertest.JSON(t, s.Bodies[0]["messages"]); err != nil || got != want {
		t.Errorf("messages = %s, %v", got, err)
	}
}

func TestFinish(t *testing.T) {
	for reason, want := range map[string]ai.Finish{"max_tokens": ai.FinishLength, "refusal": ai.FinishRefusal, "stop_sequence": ai.FinishStop} {
		_, step, err := providertest.Generate(t.Context(), anthropic.Driver, url(providertest.Serve(t, stopped(reason))), ai.Request{Model: "m"})
		if err != nil || step.Finish != want {
			t.Errorf("%s: %+v, %v", reason, step, err)
		}
	}
	s := providertest.Serve(t, []string{toolStream[0], `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`}, toolStream[:12])
	if _, _, err := providertest.Generate(t.Context(), anthropic.Driver, url(s), ai.Request{Model: "m"}); !errors.Is(err, ai.ErrProvider) || !strings.Contains(err.Error(), "Overloaded") {
		t.Errorf("err = %v", err)
	}
	if _, step, err := providertest.Generate(t.Context(), anthropic.Driver, url(s), ai.Request{Model: "m"}); step != nil || err != nil {
		t.Errorf("a cut stream has no step: %+v, %v", step, err)
	}
	if _, _, err := providertest.Generate(t.Context(), anthropic.Driver, "anthropic://K@default", ai.Request{}); err == nil || !strings.Contains(err.Error(), "AI_MODEL") {
		t.Errorf("err = %v", err)
	}
}

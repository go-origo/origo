package openai_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/go-origo/origo/ai"
	"github.com/go-origo/origo/ai/internal/providertest"
	"github.com/go-origo/origo/ai/openai"
)

func url(s *providertest.Server) string { return strings.Replace(s.URL, "://", "://KEY@", 1) }

func results(step *ai.Step) []ai.Message {
	return []ai.Message{ai.UserMessage("hi"), step.Message, {Role: ai.RoleTool, Results: []ai.Result{{ID: "c1", Content: "ok"}}}}
}

func check(t *testing.T, text string, step *ai.Step, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if text != "Let me look." || step.Message.Text != text || step.Finish != ai.FinishToolCalls || step.Usage != (ai.Usage{InputTokens: 15, OutputTokens: 20}) {
		t.Errorf("text = %q, step = %+v", text, step)
	}
	if c := step.Message.Calls; len(c) != 1 || c[0].ID != "c1" || c[0].Name != "lookup" || string(c[0].Input) != `{"id":7}` {
		t.Errorf("calls = %+v", c)
	}
}

func TestResponses(t *testing.T) {
	s := providertest.Serve(t, []string{
		`{"type":"response.created","response":{"id":"r","error":null,"incomplete_details":null,"usage":null}}`,
		`{"type":"response.output_item.done","item":{"type":"reasoning","id":"rs","encrypted_content":"enc","summary":[]}}`,
		`{"type":"response.output_text.delta","delta":"Let me "}`,
		`{"type":"response.output_text.delta","delta":"look."}`,
		`{"type":"response.function_call_arguments.delta","delta":"{\"id\":7}"}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","id":"fc","call_id":"c1","name":"lookup","arguments":"{\"id\":7}"}}`,
		`{"type":"response.completed","response":{"usage":{"input_tokens":15,"output_tokens":20}}}`,
	}, []string{`{"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"}}}`})
	req := providertest.Request("gpt", ai.UserMessage("hi"))
	text, step, err := providertest.Generate(t.Context(), openai.Driver, url(s), req)
	check(t, text, step, err)
	body := s.Bodies[0]
	if s.Paths[0] != "/responses" || s.Headers[0].Get("Authorization") != "Bearer KEY" || body["store"] != false || body["instructions"] != "Help." || s.Headers[0].Get("X-Opencode-Session") != "" {
		t.Errorf("request to %s: %v", s.Paths[0], body)
	}
	if got := providertest.JSON(t, body["text"]); !strings.Contains(got, `"strict":true`) || !strings.Contains(got, `"additionalProperties":false`) {
		t.Errorf("text = %s", got)
	}

	req.Messages = results(step)
	if _, step, err = providertest.Generate(t.Context(), openai.Driver, url(s), req); err != nil || step.Finish != ai.FinishLength {
		t.Fatal(step, err)
	}
	want := `[{"content":"hi","role":"user"},{"encrypted_content":"enc","id":"rs","summary":[],"type":"reasoning"},` +
		`{"arguments":"{\"id\":7}","call_id":"c1","id":"fc","name":"lookup","type":"function_call"},` +
		`{"call_id":"c1","output":"ok","type":"function_call_output"}]`
	if got := providertest.JSON(t, s.Bodies[1]["input"]); got != want {
		t.Errorf("input =\n%s\nwant\n%s", got, want)
	}
}

func TestOpenCode(t *testing.T) {
	stream := []string{
		`{"type":"response.output_item.done","item":{"type":"reasoning","encrypted_content":"enc"}}`,
		`{"type":"response.completed","response":{}}`,
	}
	s := providertest.Serve(t, stream, stream, stream, stream)
	req := providertest.Request("claude", ai.UserMessage("hi"))
	_, step, err := providertest.Generate(t.Context(), openai.OpenCode, url(s), req)
	if err != nil || step.Message.NativeTo != "opencode:claude" {
		t.Fatal(step, err)
	}
	other := ai.Message{Role: ai.RoleAssistant, Text: "yo", Native: []byte(`[{"encrypted_content":"of OpenAI"}]`), NativeTo: openai.Name}
	req.Messages = append(req.Messages, step.Message, other)
	if _, _, err = providertest.Generate(t.Context(), openai.OpenCode, url(s), req); err != nil {
		t.Fatal(err)
	}
	want := `[{"content":"hi","role":"user"},{"encrypted_content":"enc","type":"reasoning"},{"content":"yo","role":"assistant"}]`
	if got := providertest.JSON(t, s.Bodies[1]["input"]); got != want || s.Paths[1] != "/responses" {
		t.Errorf("input to %s =\n%s\nwant\n%s", s.Paths[1], got, want)
	}
	req.Model = "gpt" // it can't read the reasoning of claude
	if _, _, err = providertest.Generate(t.Context(), openai.OpenCode, url(s), req); err != nil {
		t.Fatal(err)
	}
	if got := providertest.JSON(t, s.Bodies[2]["input"]); strings.Contains(got, "enc") {
		t.Errorf("input of another model = %s", got)
	}
	req.Model, req.Messages = "claude", []ai.Message{ai.UserMessage("another")}
	if _, _, err = providertest.Generate(t.Context(), openai.OpenCode, url(s), req); err != nil {
		t.Fatal(err)
	}
	session := func(i int) string { return s.Headers[i].Get("X-Opencode-Session") }
	if session(0) == "" || session(0) != session(1) || session(0) == session(3) || s.Headers[0].Get("Authorization") != "Bearer KEY" {
		t.Errorf("headers = %v", s.Headers)
	}
}

func TestResponsesFailures(t *testing.T) {
	for event, kind := range map[string]error{
		`{"type":"error","code":"rate_limit_exceeded","message":"slow"}`:                                      ai.ErrRateLimited,
		`{"type":"error","error":{"type":"invalid_request_error","code":"insufficient_quota","message":"x"}}`: ai.ErrUnauthorized,
		`{"type":"response.failed","response":{"error":{"code":"server_error","message":"broken"}}}`:          ai.ErrProvider,
	} {
		if _, _, err := providertest.Generate(t.Context(), openai.Driver, url(providertest.Serve(t, []string{event})), ai.Request{Model: "m"}); !errors.Is(err, kind) {
			t.Errorf("%s: %v", event, err)
		}
	}
	_, step, err := providertest.Generate(t.Context(), openai.Driver, url(providertest.Serve(t, []string{
		`{"type":"response.refusal.delta","delta":"No."}`, `{"type":"response.completed","response":{}}`,
	})), ai.Request{Model: "m"})
	if err != nil || step.Finish != ai.FinishRefusal || step.Message.Text != "No." {
		t.Errorf("step = %+v, %v", step, err)
	}
}

func TestChat(t *testing.T) {
	s := providertest.Serve(t, []string{
		`{"choices":[{"delta":{"role":"assistant","content":"Let me "},"finish_reason":null}],"usage":null}`,
		`{"choices":[{"delta":{"content":"look."}}]}`,
		`{"choices":[{"delta":{"content":null,"tool_calls":[{"index":0,"id":"c1","function":{"name":"lookup","arguments":"{\"id\""}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":":7}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":15,"completion_tokens":20}}`, `[DONE]`,
	}, []string{`{"choices":[{"delta":{},"finish_reason":"length"}]}`})
	req := providertest.Request("llama", ai.UserMessage("hi"))
	text, step, err := providertest.Generate(t.Context(), openai.Compatible, url(s), req)
	check(t, text, step, err)
	if s.Paths[0] != "/chat/completions" || s.Headers[0].Get("Authorization") != "Bearer KEY" {
		t.Errorf("request to %s: %v", s.Paths[0], s.Headers[0])
	}

	req.Messages = results(step)
	if _, step, err = providertest.Generate(t.Context(), openai.Compatible, url(s), req); err != nil || step.Finish != ai.FinishLength {
		t.Fatal(step, err)
	}
	want := `[{"content":"Help.","role":"system"},{"content":"hi","role":"user"},` +
		`{"content":"Let me look.","role":"assistant","tool_calls":[{"function":{"arguments":"{\"id\":7}","name":"lookup"},"id":"c1","type":"function"}]},` +
		`{"content":"ok","role":"tool","tool_call_id":"c1"}]`
	if got := providertest.JSON(t, s.Bodies[1]["messages"]); got != want {
		t.Errorf("messages =\n%s\nwant\n%s", got, want)
	}
}

func TestChatParallelCalls(t *testing.T) {
	for name, stream := range map[string][]string{
		"indexes": {
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"x","arguments":"{"}},{"index":1,"id":"b","function":{"name":"y","arguments":"{"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}},{"index":1,"function":{"arguments":"}"}}]}}]}`,
		},
		"all index 0": {
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"x","arguments":"{}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"b","function":{"name":"y","arguments":"{}"}}]}}]}`,
		},
		"no index": {
			`{"choices":[{"delta":{"tool_calls":[{"id":"a","function":{"name":"x","arguments":"{}"}},{"id":"b","function":{"name":"y","arguments":"{}"}}]}}]}`,
		},
	} {
		s := providertest.Serve(t, append(stream, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`))
		_, step, err := providertest.Generate(t.Context(), openai.Compatible, url(s), ai.Request{Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		if c := step.Message.Calls; len(c) != 2 || c[0].Name != "x" || c[1].Name != "y" || string(c[0].Input) != "{}" || string(c[1].Input) != "{}" {
			t.Errorf("%s: %+v", name, c)
		}
	}
}

func TestChatFailures(t *testing.T) {
	s := providertest.Serve(t, []string{`{"error":{"message":"out of memory"}}`}, []string{`{"choices":[{"delta":{"content":"cut"}}]}`})
	if _, _, err := providertest.Generate(t.Context(), openai.Compatible, url(s), ai.Request{Model: "m"}); !errors.Is(err, ai.ErrProvider) || !strings.Contains(err.Error(), "out of memory") {
		t.Errorf("err = %v", err)
	}
	if _, step, err := providertest.Generate(t.Context(), openai.Compatible, url(s), ai.Request{Model: "m"}); step != nil || err != nil {
		t.Errorf("a cut stream has no step: %+v, %v", step, err)
	}
}

func TestChatUnknownFinish(t *testing.T) {
	s := providertest.Serve(t, []string{`{"choices":[{"delta":{"content":"half"},"finish_reason":"error"}]}`})
	if _, step, err := providertest.Generate(t.Context(), openai.Compatible, url(s), ai.Request{Model: "m"}); step != nil || !errors.Is(err, ai.ErrProvider) || !strings.Contains(err.Error(), `"error"`) {
		t.Errorf("step = %+v, %v", step, err)
	}
}

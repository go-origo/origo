package gemini_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-origo/origo/ai"
	"github.com/go-origo/origo/ai/gemini"
	"github.com/go-origo/origo/ai/internal/providertest"
)

func url(address string) string { return strings.Replace(address, "://", "://KEY@", 1) }

func TestGenerate(t *testing.T) {
	s := providertest.Serve(t, []string{
		`{"event_type":"interaction.created","interaction":{"id":"","status":"in_progress"}}`,
		`{"event_type":"step.start","index":0,"step":{"type":"thought","signature":"","summary":[{"type":"text","text":"a"}]}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"b"}}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"sig"}}`,
		`{"event_type":"step.stop","index":0}`,
		`{"event_type":"step.start","index":1,"step":{"type":"model_output"}}`,
		`{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"Let me "}}`,
		`{"event_type":"step.delta","index":1,"delta":{"type":"new_delta","text":{"any":"shape"}}}`,
		`{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"look."}}`,
		`{"event_type":"step.start","index":2,"step":{"type":"function_call","id":"c1","name":"lookup","arguments":{}}}`,
		`{"event_type":"step.delta","index":2,"delta":{"type":"arguments_delta","arguments":"{\"id\":"}}`,
		`{"event_type":"step.delta","index":2,"delta":{"type":"arguments_delta","arguments":"9007199254740993}"}}`,
		`{"event_type":"new.event"}`,
		`{"event_type":"interaction.completed","interaction":{"status":"requires_action","usage":{"total_input_tokens":15,"total_output_tokens":12,"total_thought_tokens":8}}}`,
		`[DONE]`,
	}, []string{`{"event_type":"interaction.completed","interaction":{"status":"incomplete"}}`})
	req := providertest.Request("gemini-helium", ai.UserMessage("hi"))
	text, step, err := providertest.Generate(t.Context(), gemini.Driver, url(s.URL), req)
	if err != nil {
		t.Fatal(err)
	}
	if text != "Let me look." || step.Message.Text != text || step.Finish != ai.FinishToolCalls || step.Usage != (ai.Usage{InputTokens: 15, OutputTokens: 20}) {
		t.Errorf("text = %q, step = %+v", text, step)
	}
	if c := step.Message.Calls; len(c) != 1 || c[0].ID != "c1" || c[0].Name != "lookup" || string(c[0].Input) != `{"id":9007199254740993}` {
		t.Errorf("calls = %+v", c)
	}
	body, header := s.Bodies[0], s.Headers[0]
	if s.Paths[0] != "/interactions" || header.Get("X-Goog-Api-Key") != "KEY" || header.Get("Api-Revision") == "" || header.Get("Authorization") != "" {
		t.Errorf("request to %s: %v", s.Paths[0], header)
	}
	if body["store"] != false || body["system_instruction"] != "Help." {
		t.Errorf("body = %v", body)
	}
	schema := `{"additionalProperties":false,"properties":{"id":{"type":"integer"}},"required":["id"],"type":"object"}`
	if got, want := providertest.JSON(t, body["response_format"]), `{"mime_type":"application/json","schema":`+schema+`,"type":"text"}`; got != want {
		t.Errorf("response_format = %s", got)
	}
	if got, want := providertest.JSON(t, body["tools"]), `[{"description":"Find.","name":"lookup","parameters":`+schema+`,"type":"function"}]`; got != want {
		t.Errorf("tools = %s", got)
	}

	native := string(step.Message.Native)
	want := `[{"signature":"sig","summary":[{"type":"text","text":"a"},{"type":"text","text":"b"}],"type":"thought"},` +
		`{"content":[{"text":"Let me look.","type":"text"}],"type":"model_output"},` +
		`{"arguments":{"id":9007199254740993},"id":"c1","name":"lookup","type":"function_call"}]`
	if native != want || step.Message.NativeTo != gemini.Name {
		t.Errorf("native to %q =\n%s\nwant\n%s", step.Message.NativeTo, native, want)
	}

	// The second message is of another provider, so its fields are sent.
	foreign := step.Message
	foreign.NativeTo = "anthropic"
	foreign.Calls = []ai.Call{{ID: "c0", Name: "lookup", Input: []byte(`"{bad"`)}}
	req.Messages = []ai.Message{
		ai.UserMessage("hi"), foreign, {Role: ai.RoleTool, Results: []ai.Result{{ID: "c0", Name: "lookup", Content: "no", IsError: true}}}, step.Message,
	}
	req.MaxOutputTokens = 9
	if _, step, err = providertest.Generate(t.Context(), gemini.Driver, url(s.URL), req); err != nil || step.Finish != ai.FinishLength {
		t.Fatal(step, err)
	}
	input := providertest.JSON(t, s.Bodies[1]["input"])
	for _, part := range []string{
		`[{"content":[{"text":"hi","type":"text"}],"type":"user_input"},{"content":[{"text":"Let me look.","type":"text"}],"type":"model_output"},`,
		`{"arguments":{},"id":"c0","name":"lookup","type":"function_call"},`,
		`{"call_id":"c0","is_error":true,"name":"lookup","result":[{"text":"no","type":"text"}],"type":"function_result"},{"signature":"sig",`,
	} {
		if !strings.Contains(input, part) {
			t.Errorf("input = %s\nhas no %s", input, part)
		}
	}
	if got := providertest.JSON(t, s.Bodies[1]["generation_config"]); got != `{"max_output_tokens":9}` {
		t.Errorf("generation_config = %s", got)
	}
}

// The start of a step can have the first text, or the whole call.
func TestStartWithContent(t *testing.T) {
	s := providertest.Serve(t, []string{
		`{"event_type":"step.start","index":0,"step":{"type":"thought"}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":null}}`,
		`{"event_type":"step.start","index":1,"step":{"type":"model_output","content":[{"type":"text","text":"Based"}]}}`,
		`{"event_type":"step.delta","index":1,"delta":{"type":"text","text":" on"}}`,
		`{"event_type":"step.start","index":2,"step":{"type":"function_call","id":"a","name":"x","arguments":{"n":1},"signature":"s"}}`,
		`{"event_type":"step.start","index":3,"step":{"type":"function_call","id":"b","name":"y","arguments":{}}}`,
		`{"event_type":"interaction.completed","interaction":{"status":"requires_action"}}`,
	}, []string{
		`{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"cut"}]}}`,
	})
	text, step, err := providertest.Generate(t.Context(), gemini.Driver, url(s.URL), ai.Request{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"type":"thought"},{"content":[{"text":"Based on","type":"text"}],"type":"model_output"},` +
		`{"arguments":{"n":1},"id":"a","name":"x","signature":"s","type":"function_call"},{"arguments":{},"id":"b","name":"y","type":"function_call"}]`
	if text != "Based on" || step.Message.Text != text || string(step.Message.Native) != want {
		t.Errorf("text = %q, step = %+v", text, step)
	}
	if c := step.Message.Calls; len(c) != 2 || string(c[0].Input) != `{"n":1}` || string(c[1].Input) != "{}" {
		t.Errorf("calls = %+v", c)
	}
	if _, step, err = providertest.Generate(t.Context(), gemini.Driver, url(s.URL), ai.Request{Model: "m"}); step != nil || err != nil {
		t.Errorf("a cut stream has no step: %+v, %v", step, err)
	}
}

func TestFailures(t *testing.T) {
	for event, kind := range map[string]error{
		`{"event_type":"error","error":{"code":"too_many_requests","message":"slow"}}`:        ai.ErrRateLimited,
		`{"event_type":"error","error":{"code":"payment_required","message":"empty"}}`:        ai.ErrUnauthorized,
		`{"event_type":"error","error":{"code":"model_not_found","message":"no"}}`:            ai.ErrRejected,
		`{"event_type":"error","error":{"code":"service_unavailable","message":"busy"}}`:      ai.ErrProvider,
		`{"event_type":"interaction.completed","interaction":{"status":"failed"}}`:            ai.ErrProvider,
		`{"event_type":"interaction.completed","interaction":{"status":"some_later_status"}}`: ai.ErrProvider,
	} {
		_, _, err := providertest.Generate(t.Context(), gemini.Driver, url(providertest.Serve(t, []string{event}).URL), ai.Request{Model: "m"})
		e, ok := errors.AsType[*ai.Error](err)
		if !ok || !errors.Is(err, kind) || (e.Kind == nil) != (kind == ai.ErrProvider) {
			t.Errorf("%s: %v", event, err)
		}
	}
	text, step, err := providertest.Generate(t.Context(), gemini.Driver, url(providertest.Serve(t, []string{
		`{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"Well"}}`,
		`{"event_type":"error","error":{"code":"safety","message":"blocked"}}`,
	}).URL), ai.Request{Model: "m"})
	if err != nil || step.Finish != ai.FinishRefusal || step.Message.Text != "Well" || text != "Well" {
		t.Errorf("blocked: %+v, %v", step, err)
	}
}

// Google answers a wrong key like this, not with the 401 of its reference.
func TestWrongKey(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`[{"error":{"code":400,"message":"API key not valid.","status":"INVALID_ARGUMENT",` +
			`"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID"}]}}]`))
	}))
	defer s.Close()
	_, _, err := providertest.Generate(t.Context(), gemini.Driver, url(s.URL), ai.Request{Model: "m"})
	if !errors.Is(err, ai.ErrUnauthorized) || !strings.Contains(err.Error(), "API key not valid.") {
		t.Errorf("err = %v", err)
	}
}

package openai

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"iter"
	"strings"

	"github.com/go-origo/origo/ai"
	"github.com/go-origo/origo/ai/internal/provider"
)

type chat struct{ api provider.API }

func (c *chat) body(req ai.Request) (object, error) {
	if req.Model == "" {
		return nil, errNoModel
	}
	var messages []object
	if req.Instructions != "" {
		messages = append(messages, object{"role": "system", "content": req.Instructions})
	}
	for _, m := range req.Messages {
		for _, r := range m.Results {
			messages = append(messages, object{"role": "tool", "tool_call_id": r.ID, "content": r.Content})
		}
		if m.Text == "" && len(m.Calls) == 0 {
			continue
		}
		role := "user"
		if m.Role == ai.RoleAssistant {
			role = "assistant"
		}
		o := object{"role": role, "content": m.Text}
		var calls []object
		for _, call := range m.Calls {
			calls = append(calls, object{"id": call.ID, "type": "function", "function": object{"name": call.Name, "arguments": arguments(call)}})
		}
		if len(calls) > 0 {
			o["tool_calls"] = calls
		}
		messages = append(messages, o)
	}
	body := object{
		"model": req.Model, "messages": messages, "stream": true,
		"stream_options": object{"include_usage": true},
	}
	if req.MaxOutputTokens > 0 {
		body["max_tokens"] = req.MaxOutputTokens
	}
	var tools []object
	for _, t := range req.Tools {
		tools = append(tools, object{"type": "function", "function": object{"name": t.Name, "description": t.Description, "parameters": t.Schema}})
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if req.Output != nil {
		schema, strict, err := provider.OutputSchema(req.Output)
		if err != nil {
			return nil, err
		}
		body["response_format"] = object{"type": "json_schema", "json_schema": object{"name": "output", "schema": schema, "strict": strict}}
	}
	return body, nil
}

type chatChunk struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			Refusal   string `json:"refusal"`
			ToolCalls []struct {
				Index    *int   `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		Prompt     int `json:"prompt_tokens"`
		Completion int `json:"completion_tokens"`
	} `json:"usage"`
	Error jsontext.Value `json:"error"`
}

// partial is a tool call while it comes in.
type partial struct {
	index    int
	id, name string
	input    strings.Builder
}

// Generate implements ai.Provider.
func (c *chat) Generate(ctx context.Context, req ai.Request) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		body, err := c.body(req)
		if err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		step := &ai.Step{}
		var text strings.Builder
		var calls []*partial
		refused := false
		for data, err := range c.api.Stream(ctx, "/chat/completions", authorization(c.api), body) {
			if err != nil {
				yield(ai.Chunk{}, err)
				return
			}
			var e chatChunk
			if err := json.Unmarshal(data, &e); err != nil {
				yield(ai.Chunk{}, shape(c.api, err))
				return
			}
			if len(e.Error) > 0 && e.Error.Kind() != 'n' {
				var p provider.Problem
				if json.Unmarshal(e.Error, &p) != nil {
					_ = json.Unmarshal(e.Error, &p.Message)
				}
				yield(ai.Chunk{}, c.api.Failed(0, p))
				return
			}
			if e.Usage.Prompt+e.Usage.Completion > 0 { // the last chunk, or a running total
				step.Usage = ai.Usage{InputTokens: e.Usage.Prompt, OutputTokens: e.Usage.Completion}
			}
			if len(e.Choices) == 0 {
				continue
			}
			choice := e.Choices[0]
			refused = refused || choice.Delta.Refusal != ""
			for _, t := range choice.Delta.ToolCalls {
				var call *partial
				if t.Index != nil {
					for _, p := range calls {
						// Some servers send whole calls that all have the index 0.
						if p.index == *t.Index && (t.ID == "" || t.ID == p.id) {
							call = p
						}
					}
				} else if t.ID == "" && len(calls) > 0 {
					call = calls[len(calls)-1]
				}
				if call == nil {
					call = &partial{id: t.ID, index: len(calls)}
					if t.Index != nil {
						call.index = *t.Index
					}
					calls = append(calls, call)
				}
				call.name += t.Function.Name
				call.input.WriteString(t.Function.Arguments)
			}
			if delta := choice.Delta.Content + choice.Delta.Refusal; delta != "" {
				text.WriteString(delta)
				if !yield(ai.Chunk{Text: delta}, nil) {
					return
				}
			}
			switch choice.FinishReason {
			case "":
			case "length":
				step.Finish = ai.FinishLength
			case "content_filter":
				step.Finish = ai.FinishRefusal
			case "stop", "tool_calls", "function_call", "eos_token", "stop_sequence":
				step.Finish = ai.FinishStop
			default: // an answer that may be incomplete must not pass for a finished one
				yield(ai.Chunk{}, &ai.Error{Detail: fmt.Sprintf("%s stopped for an unknown reason: %.50q", c.api.Name, choice.FinishReason)})
				return
			}
		}
		if step.Finish == "" {
			return // the stream was cut
		}
		switch {
		case refused:
			step.Finish = ai.FinishRefusal
		case step.Finish == ai.FinishStop && len(calls) > 0: // some servers say stop
			step.Finish = ai.FinishToolCalls
		}
		for _, p := range calls {
			step.Message.Calls = append(step.Message.Calls, ai.Call{ID: p.id, Name: p.name, Input: jsontext.Value(p.input.String())})
		}
		step.Message.Text = text.String()
		yield(ai.Chunk{Done: step}, nil)
	}
}

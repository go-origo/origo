// Package gemini is the driver of origo/ai for Gemini, on the Interactions API of Google
// (https://aistudio.google.com/docs/interactions-overview) with net/http.
//
// Import the package in bootstrap and select it with AI_DRIVER=gemini:
//
//	import _ "github.com/go-origo/origo/ai/gemini"
//
//	AI_DRIVER=gemini
//	AI_URL=gemini://KEY@default
//	AI_MODEL=gemini-helium
//
// https://KEY@proxy.example.com/v1beta as AI_URL sends the requests through a proxy instead.
//
// Driver asks Google not to store the interactions. The thoughts of the model go back to it
// unchanged between the steps of a run, as the API requires, in ai.Message.Native.
package gemini

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/go-origo/origo/ai"
	"github.com/go-origo/origo/ai/internal/provider"
)

// Name is the AI_DRIVER value that selects the driver.
const Name = "gemini"

const (
	base     = "https://generativelanguage.googleapis.com/v1beta"
	revision = "2026-05-20"
)

// Driver connects origo/ai to Gemini. Importing the package adds it to every app.
var Driver = ai.RegisterDriver(ai.Driver{
	Name: Name,
	Open: func(url string) (ai.Provider, error) {
		c, err := parse(url)
		if err != nil {
			return nil, err
		}
		return c, nil
	},
	Validate: func(url string) error {
		_, err := parse(url)
		return err
	},
})

type client struct{ api provider.API }

func parse(url string) (*client, error) {
	address, key, err := provider.ParseURL(url, Name, base)
	if err != nil {
		return nil, err
	}
	return &client{provider.API{Name: "Gemini", Base: address, Key: key}}, nil
}

type object = map[string]any

func newRequest(req ai.Request) (object, error) {
	if req.Model == "" {
		return nil, errors.New("ai: AI_MODEL is not set: use a model such as gemini-helium")
	}
	var input []any
	for _, m := range req.Messages {
		if m.NativeTo == Name && len(m.Native) > 0 {
			var steps []jsontext.Value
			if err := json.Unmarshal(m.Native, &steps); err != nil {
				return nil, err
			}
			for _, s := range steps {
				input = append(input, s)
			}
			continue
		}
		for _, r := range m.Results {
			input = append(input, object{"type": "function_result", "call_id": r.ID, "name": r.Name, "result": text(r.Content), "is_error": r.IsError})
		}
		if m.Text != "" {
			kind := "user_input"
			if m.Role == ai.RoleAssistant {
				kind = "model_output"
			}
			input = append(input, object{"type": kind, "content": text(m.Text)})
		}
		for _, c := range m.Calls {
			input = append(input, object{"type": "function_call", "id": c.ID, "name": c.Name, "arguments": arguments(c.Input)})
		}
	}
	body := object{"model": req.Model, "input": input, "stream": true, "store": false}
	if req.Instructions != "" {
		body["system_instruction"] = req.Instructions
	}
	if req.MaxOutputTokens > 0 {
		body["generation_config"] = object{"max_output_tokens": req.MaxOutputTokens}
	}
	var tools []object
	for _, t := range req.Tools {
		// The parameters of a function take the same part of JSON Schema as the output.
		schema, _, err := provider.OutputSchema(t.Schema)
		if err != nil {
			return nil, err
		}
		tools = append(tools, object{"type": "function", "name": t.Name, "description": t.Description, "parameters": schema})
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if req.Output != nil {
		schema, _, err := provider.OutputSchema(req.Output)
		if err != nil {
			return nil, err
		}
		body["response_format"] = object{"type": "text", "mime_type": "application/json", "schema": schema}
	}
	return body, nil
}

func text(s string) []object { return []object{{"type": "text", "text": s}} }

// arguments is input, or an empty object for one that is not a JSON object.
func arguments(input jsontext.Value) jsontext.Value {
	if input.Kind() != '{' || !input.IsValid() {
		return jsontext.Value("{}")
	}
	return input
}

type event struct {
	Type        string                    `json:"event_type"`
	Index       int                       `json:"index"`
	Step        map[string]jsontext.Value `json:"step"`
	Delta       jsontext.Value            `json:"delta"`
	Interaction struct {
		Status string `json:"status"`
		Usage  struct {
			Input   int `json:"total_input_tokens"`
			Output  int `json:"total_output_tokens"`
			Thought int `json:"total_thought_tokens"`
		} `json:"usage"`
	} `json:"interaction"`
	Error provider.Problem `json:"error"`
}

// open is a step while it comes in.
type open struct {
	step                       map[string]jsontext.Value
	text, signature, arguments strings.Builder
	summary                    []jsontext.Value
}

// start returns the text of the answer that the start of a step can already have.
func (o *open) start() (string, error) {
	var content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if data := o.step["content"]; data.Kind() == '[' {
		if err := json.Unmarshal(data, &content); err != nil {
			return "", err
		}
	}
	for _, c := range content {
		if c.Type == "text" {
			o.text.WriteString(c.Text)
		}
	}
	return o.text.String(), nil
}

// add reads a delta and returns the text of the answer in it. It skips the types it does not
// know, as the API asks.
func (o *open) add(data jsontext.Value) (string, error) {
	var kind struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &kind); err != nil {
		return "", err
	}
	var d struct {
		Text      string         `json:"text"`
		Signature string         `json:"signature"`
		Arguments string         `json:"arguments"`
		Content   jsontext.Value `json:"content"`
	}
	switch kind.Type {
	case "text", "thought_signature", "arguments_delta", "thought_summary":
		if err := json.Unmarshal(data, &d); err != nil {
			return "", err
		}
	}
	o.text.WriteString(d.Text)
	o.signature.WriteString(d.Signature)
	o.arguments.WriteString(d.Arguments)
	if d.Content.Kind() == '{' {
		o.summary = append(o.summary, d.Content)
	}
	return d.Text, nil
}

// blocked are the error codes of an answer that a policy stopped.
var blocked = []string{"safety", "recitation", "language", "prohibited_content", "spii", "blocklist", "content_blocked"}

// Generate implements ai.Provider.
func (c *client) Generate(ctx context.Context, req ai.Request) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		body, err := newRequest(req)
		if err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		header := http.Header{"Api-Revision": {revision}}
		if c.api.Key != "" {
			header.Set("X-Goog-Api-Key", c.api.Key)
		}
		steps := map[int]*open{}
		var written strings.Builder
		for data, err := range c.api.Stream(ctx, "/interactions", header, body) {
			if err != nil {
				yield(ai.Chunk{}, err)
				return
			}
			var e event
			var delta string
			err := json.Unmarshal(data, &e)
			if err == nil && e.Type == "step.start" {
				steps[e.Index] = &open{step: e.Step}
				delta, err = steps[e.Index].start()
			} else if o := steps[e.Index]; err == nil && e.Type == "step.delta" && o != nil {
				delta, err = o.add(e.Delta)
			}
			if err != nil {
				yield(ai.Chunk{}, &ai.Error{Detail: "Gemini sent an event of another shape", Err: err})
				return
			}
			switch e.Type {
			case "error":
				if code, _ := e.Error.Code.(string); slices.Contains(blocked, code) {
					yield(ai.Chunk{Done: &ai.Step{Finish: ai.FinishRefusal, Message: ai.Message{Text: written.String()}}}, nil)
					return
				}
				yield(ai.Chunk{}, c.api.Failed(0, e.Error))
				return
			case "step.start", "step.delta":
				written.WriteString(delta)
				if delta != "" && !yield(ai.Chunk{Text: delta}, nil) {
					return
				}
			case "interaction.completed":
				step, err := finish(steps, e.Interaction.Status)
				if err != nil {
					yield(ai.Chunk{}, err)
					return
				}
				step.Message.Text = written.String()
				usage := e.Interaction.Usage
				step.Usage = ai.Usage{InputTokens: usage.Input, OutputTokens: usage.Output + usage.Thought}
				yield(ai.Chunk{Done: step}, nil)
				return
			}
		}
	}
}

func finish(steps map[int]*open, status string) (*ai.Step, error) {
	step := &ai.Step{}
	switch status {
	case "completed":
		step.Finish = ai.FinishStop
	case "requires_action":
		step.Finish = ai.FinishToolCalls
	case "incomplete", "requires_continuation":
		step.Finish = ai.FinishLength
	default:
		return nil, &ai.Error{Detail: fmt.Sprintf("Gemini ended the interaction with the status %q", status)}
	}
	var native []map[string]jsontext.Value
	for _, i := range slices.Sorted(maps.Keys(steps)) {
		o := steps[i]
		str := func(key string) (s string) {
			_ = json.Unmarshal(o.step[key], &s)
			return s
		}
		set := map[string]any{}
		switch str("type") {
		case "model_output":
			if o.text.Len() > 0 {
				set["content"] = text(o.text.String())
			}
		case "thought":
			if o.signature.Len() > 0 {
				set["signature"] = o.signature.String()
			}
			if len(o.summary) > 0 {
				var summary []jsontext.Value
				_ = json.Unmarshal(o.step["summary"], &summary) // the start can have the first part
				set["summary"] = append(summary, o.summary...)
			}
		case "function_call":
			input := jsontext.Value(o.arguments.String())
			if len(input) == 0 {
				input = o.step["arguments"]
			}
			step.Message.Calls = append(step.Message.Calls, ai.Call{ID: str("id"), Name: str("name"), Input: input})
			set["arguments"] = arguments(input)
		}
		for key, v := range set {
			data, err := json.Marshal(v, json.Deterministic(true))
			if err != nil {
				return nil, err
			}
			o.step[key] = data
		}
		native = append(native, o.step)
	}
	if len(native) > 0 {
		data, err := json.Marshal(native, json.Deterministic(true))
		if err != nil {
			return nil, err
		}
		step.Message.Native, step.Message.NativeTo = data, Name
	}
	return step, nil
}

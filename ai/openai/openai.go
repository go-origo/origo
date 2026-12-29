// Package openai has three drivers of origo/ai, on net/http: Driver for the Responses API of
// OpenAI (https://developers.openai.com/api), OpenCode for the same API at OpenCode, and
// Compatible for the Chat Completions API, which Ollama, vLLM, OpenRouter, Groq and others
// speak too.
//
// Import the package in bootstrap and select one with AI_DRIVER:
//
//	import _ "github.com/go-origo/origo/ai/openai"
//
//	AI_DRIVER=openai
//	AI_URL=openai://KEY@default
//	AI_MODEL=gpt-6.2-sol
//
// OpenCode, with every paid text model of https://opencode.ai/docs/console/models, those of
// Anthropic and Google included. It keeps its free models for its own client:
//
//	AI_DRIVER=opencode
//	AI_URL=opencode://KEY@default
//	AI_MODEL=claude-sonnet-5-6
//
// Ollama on this machine, and a service with a key:
//
//	AI_DRIVER=openai-compatible
//	AI_URL=http://localhost:11434/v1
//	AI_MODEL=llama3.2
//
//	AI_URL=https://KEY@openrouter.ai/api/v1
//
// Driver and OpenCode ask not to store the responses. The reasoning of the model goes back to it
// between the steps of a run, encrypted, in ai.Message.Native.
package openai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"strings"

	"github.com/go-origo/origo/ai"
	"github.com/go-origo/origo/ai/internal/provider"
)

const (
	// Name is the AI_DRIVER value that selects Driver.
	Name = "openai"
	// OpenCodeName is the AI_DRIVER value that selects OpenCode.
	OpenCodeName = "opencode"
	// CompatibleName is the AI_DRIVER value that selects Compatible.
	CompatibleName = "openai-compatible"

	base         = "https://api.openai.com/v1"
	openCodeBase = "https://opencode.ai/inference/openai/v1"
)

// Driver connects origo/ai to OpenAI. Importing the package adds it to every app.
var Driver = driver(Name, func(url string) (ai.Provider, error) {
	address, key, err := provider.ParseURL(url, Name, base)
	if err != nil {
		return nil, err
	}
	return &responses{api("OpenAI", address, key), Name}, nil
})

// OpenCode connects origo/ai to the models of OpenCode, which translates the Responses API for
// those that speak another. Importing the package adds it to every app.
var OpenCode = driver(OpenCodeName, func(url string) (ai.Provider, error) {
	address, key, err := provider.ParseURL(url, OpenCodeName, openCodeBase)
	if err != nil {
		return nil, err
	}
	return &responses{api("OpenCode", address, key), OpenCodeName}, nil
})

// Compatible connects origo/ai to a server with the Chat Completions API of OpenAI. Importing
// the package adds it to every app.
var Compatible = driver(CompatibleName, func(url string) (ai.Provider, error) {
	address, key, err := provider.ParseURL(url, "", "")
	if err != nil {
		return nil, err
	}
	return &chat{api("the AI server", address, key)}, nil
})

func driver(name string, open func(string) (ai.Provider, error)) ai.Driver {
	return ai.RegisterDriver(ai.Driver{Name: name, Open: open, Validate: func(url string) error {
		_, err := open(url)
		return err
	}})
}

func api(name, address, key string) provider.API {
	return provider.API{Name: name, Base: address, Key: key, NoCredit: []string{"insufficient_quota"}}
}

func authorization(a provider.API) http.Header {
	h := http.Header{}
	if a.Key != "" {
		h.Set("Authorization", "Bearer "+a.Key)
	}
	return h
}

var errNoModel = errors.New("ai: AI_MODEL is not set: set it to a model of the provider")

type object = map[string]any

func shape(a provider.API, err error) error {
	return &ai.Error{Detail: a.Name + " sent an event of another shape", Err: err}
}

func arguments(c ai.Call) string {
	if c.Input.Kind() != '{' { // it was no valid JSON
		return "{}"
	}
	return string(c.Input)
}

type responses struct {
	api  provider.API
	name string
}

// owner is the NativeTo of the answers to req. OpenCode has models of many vendors, and one
// can't read the encrypted reasoning of another.
func (c *responses) owner(req ai.Request) string {
	if c.name == OpenCodeName {
		return c.name + ":" + req.Model
	}
	return c.name
}

func (c *responses) header(req ai.Request) http.Header {
	h := authorization(c.api)
	if c.name == OpenCodeName {
		// OpenCode wants an ID that stays the same in a conversation, for its prompt cache.
		// ponytail: conversations that start the same share it, until Request has an ID.
		start := sha256.New()
		_, _ = fmt.Fprintf(start, "%q %q", req.Model, req.Instructions)
		if len(req.Messages) > 0 {
			_, _ = fmt.Fprintf(start, " %q", req.Messages[0].Text)
		}
		h.Set("X-Opencode-Session", "ses_"+hex.EncodeToString(start.Sum(nil)[:16]))
	}
	return h
}

func (c *responses) body(req ai.Request) (object, error) {
	if req.Model == "" {
		return nil, errNoModel
	}
	var input []any
	for _, m := range req.Messages {
		if m.NativeTo == c.owner(req) && len(m.Native) > 0 {
			var items []jsontext.Value
			if err := json.Unmarshal(m.Native, &items); err != nil {
				return nil, err
			}
			for _, item := range items {
				input = append(input, item)
			}
			continue
		}
		for _, r := range m.Results {
			input = append(input, object{"type": "function_call_output", "call_id": r.ID, "output": r.Content})
		}
		if m.Text != "" {
			role := "user"
			if m.Role == ai.RoleAssistant {
				role = "assistant"
			}
			input = append(input, object{"role": role, "content": m.Text})
		}
		for _, call := range m.Calls {
			input = append(input, object{"type": "function_call", "call_id": call.ID, "name": call.Name, "arguments": arguments(call)})
		}
	}
	body := object{
		"model": req.Model, "input": input, "stream": true, "store": false,
		"include": []string{"reasoning.encrypted_content"},
	}
	if req.Instructions != "" {
		body["instructions"] = req.Instructions
	}
	if req.MaxOutputTokens > 0 {
		body["max_output_tokens"] = req.MaxOutputTokens
	}
	var tools []object
	for _, t := range req.Tools {
		tools = append(tools, object{"type": "function", "name": t.Name, "description": t.Description, "parameters": t.Schema, "strict": false})
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if req.Output != nil {
		schema, strict, err := provider.OutputSchema(req.Output)
		if err != nil {
			return nil, err
		}
		body["text"] = object{"format": object{"type": "json_schema", "name": "output", "schema": schema, "strict": strict}}
	}
	return body, nil
}

type responsesEvent struct {
	Type     string         `json:"type"`
	Delta    any            `json:"delta"`
	Item     jsontext.Value `json:"item"`
	Response struct {
		Error             provider.Problem `json:"error"`
		IncompleteDetails struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Usage struct {
			Input  int `json:"input_tokens"`
			Output int `json:"output_tokens"`
		} `json:"usage"`
	} `json:"response"`
	// An error event has these at the top or in Error.
	Code    any              `json:"code"`
	Message string           `json:"message"`
	Error   provider.Problem `json:"error"`
}

// Generate implements ai.Provider.
func (c *responses) Generate(ctx context.Context, req ai.Request) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		body, err := c.body(req)
		if err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		step := &ai.Step{Finish: ai.FinishStop}
		var text strings.Builder
		var items []jsontext.Value
		for data, err := range c.api.Stream(ctx, "/responses", c.header(req), body) {
			if err != nil {
				yield(ai.Chunk{}, err)
				return
			}
			var e responsesEvent
			if err := json.Unmarshal(data, &e); err != nil {
				yield(ai.Chunk{}, shape(c.api, err))
				return
			}
			switch e.Type {
			case "error":
				if e.Error.Message == "" {
					e.Error = provider.Problem{Code: e.Code, Message: e.Message}
				}
				yield(ai.Chunk{}, c.api.Failed(0, e.Error))
				return
			case "response.failed":
				yield(ai.Chunk{}, c.api.Failed(0, e.Response.Error))
				return
			case "response.output_text.delta", "response.refusal.delta":
				if e.Type == "response.refusal.delta" {
					step.Finish = ai.FinishRefusal
				}
				if delta, _ := e.Delta.(string); delta != "" {
					text.WriteString(delta)
					if !yield(ai.Chunk{Text: delta}, nil) {
						return
					}
				}
			case "response.output_item.done":
				var item struct {
					Type      string `json:"type"`
					CallID    string `json:"call_id"`
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				}
				if err := json.Unmarshal(e.Item, &item); err != nil {
					yield(ai.Chunk{}, shape(c.api, err))
					return
				}
				items = append(items, e.Item)
				if item.Type == "function_call" {
					step.Message.Calls = append(step.Message.Calls, ai.Call{ID: item.CallID, Name: item.Name, Input: jsontext.Value(item.Arguments)})
				}
			case "response.completed", "response.incomplete":
				switch {
				case e.Type == "response.incomplete" && e.Response.IncompleteDetails.Reason == "content_filter":
					step.Finish = ai.FinishRefusal
				case e.Type == "response.incomplete":
					step.Finish = ai.FinishLength
				case len(step.Message.Calls) > 0:
					step.Finish = ai.FinishToolCalls
				}
				if len(items) > 0 {
					native, err := json.Marshal(items)
					if err != nil {
						yield(ai.Chunk{}, err)
						return
					}
					step.Message.Native, step.Message.NativeTo = native, c.owner(req)
				}
				step.Message.Text = text.String()
				step.Usage = ai.Usage{InputTokens: e.Response.Usage.Input, OutputTokens: e.Response.Usage.Output}
				yield(ai.Chunk{Done: step}, nil)
				return
			}
		}
	}
}

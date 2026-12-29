// Package anthropic is the driver of origo/ai for Claude, on the Messages API of Anthropic
// (https://platform.claude.com/docs) with net/http.
//
// Import it in bootstrap and select it with AI_DRIVER=anthropic:
//
//	import _ "github.com/go-origo/origo/ai/anthropic"
//
//	AI_DRIVER=anthropic
//	AI_URL=anthropic://KEY@default
//	AI_MODEL=claude-opus-5-5
//
// https://KEY@proxy.example.com as AI_URL sends the requests through a proxy instead.
//
// The reasoning of the model goes back to it unchanged between the steps of a run, as the API
// requires, in ai.Message.Native. Claude also binds it to the instructions, the tools and the
// messages before it: when a stored conversation goes on with others, the driver logs a warning
// and asks again without the reasoning that no longer fits.
package anthropic

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/go-origo/origo/ai"
	"github.com/go-origo/origo/ai/internal/provider"
)

// Name is the AI_DRIVER value that selects the driver.
const Name = "anthropic"

const (
	base    = "https://api.anthropic.com"
	version = "2026-10-21"
	// maxTokens is the limit of a step without MaxOutputTokens, which the API requires. It
	// has room for the reasoning.
	maxTokens = 32000
	// bindingBeta lets a request drop the reasoning that is bound to another conversation.
	bindingBeta = "thinking-binding-controls-2026-08-01"
)

// errSchema is an answer the API gave up fitting to the schema of the output.
var errSchema = fmt.Errorf("%w: Claude did not fit the answer to the schema", ai.ErrInvalidOutput)

// Driver connects origo/ai to Claude. Importing the package adds it to every app.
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
	return &client{provider.API{Name: "Anthropic", Base: address, Key: key}}, nil
}

type (
	object  = map[string]any
	request struct {
		Model        string    `json:"model"`
		MaxTokens    int       `json:"max_tokens"`
		Stream       bool      `json:"stream"`
		System       string    `json:"system,omitzero"`
		Messages     []message `json:"messages"`
		Tools        []object  `json:"tools,omitempty"`
		OutputConfig object    `json:"output_config,omitempty"`
		Thinking     object    `json:"thinking,omitempty"`
		// CacheControl caches the conversation, which every step of a run sends again.
		CacheControl object `json:"cache_control,omitempty"`
	}
	message struct {
		Role    string           `json:"role"`
		Content []jsontext.Value `json:"content"`
	}
)

func block(o object) (jsontext.Value, error) { return json.Marshal(o, json.Deterministic(true)) }

func newRequest(req ai.Request) (*request, error) {
	if req.Model == "" {
		return nil, errors.New("ai: AI_MODEL is not set: use a model such as claude-opus-5-5")
	}
	r := &request{Model: req.Model, MaxTokens: req.MaxOutputTokens, Stream: true, System: req.Instructions}
	if r.MaxTokens <= 0 {
		r.MaxTokens = maxTokens
	}
	for _, t := range req.Tools {
		r.Tools = append(r.Tools, object{"name": t.Name, "description": t.Description, "input_schema": t.Schema})
	}
	if len(r.Tools) > 0 {
		r.CacheControl = object{"type": "ephemeral"}
	}
	if req.Output != nil {
		schema, _, err := provider.OutputSchema(req.Output)
		if err != nil {
			return nil, err
		}
		r.OutputConfig = object{"format": object{"type": "json_schema", "schema": schema}}
	}
	for _, m := range req.Messages {
		content, err := encode(m)
		if err != nil {
			return nil, err
		}
		if len(content) == 0 { // the API refuses a message without content
			continue
		}
		role := "user"
		if m.Role == ai.RoleAssistant {
			role = "assistant"
		}
		r.Messages = append(r.Messages, message{role, content})
	}
	return r, nil
}

func encode(m ai.Message) ([]jsontext.Value, error) {
	var content []jsontext.Value
	if m.NativeTo == Name && len(m.Native) > 0 {
		err := json.Unmarshal(m.Native, &content)
		return content, err
	}
	var blocks []object
	for _, r := range m.Results {
		blocks = append(blocks, object{"type": "tool_result", "tool_use_id": r.ID, "content": r.Content, "is_error": r.IsError})
	}
	if strings.TrimSpace(m.Text) != "" { // the API refuses a blank text
		blocks = append(blocks, object{"type": "text", "text": m.Text})
	}
	for _, c := range m.Calls {
		blocks = append(blocks, object{"type": "tool_use", "id": c.ID, "name": c.Name, "input": inputObject(c.Input)})
	}
	for _, b := range blocks {
		v, err := block(b)
		if err != nil {
			return nil, err
		}
		content = append(content, v)
	}
	return content, nil
}

// inputObject is input, or an empty object for one that is not an object, which the API refuses.
func inputObject(input jsontext.Value) jsontext.Value {
	if input.Kind() != '{' {
		return jsontext.Value("{}")
	}
	return input
}

type event struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message struct {
		Usage usage `json:"usage"`
	} `json:"message"`
	ContentBlock object `json:"content_block"`
	Delta        struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		Signature   string `json:"signature"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage usage            `json:"usage"`
	Error provider.Problem `json:"error"`
}

// usage has pointers, since a message_delta repeats only some counts.
type usage struct {
	Input      *int `json:"input_tokens"`
	CacheRead  *int `json:"cache_read_input_tokens"`
	CacheWrite *int `json:"cache_creation_input_tokens"`
	Output     *int `json:"output_tokens"`
}

func (u *usage) merge(v usage) {
	for to, from := range map[**int]*int{&u.Input: v.Input, &u.CacheRead: v.CacheRead, &u.CacheWrite: v.CacheWrite, &u.Output: v.Output} {
		if from != nil {
			*to = from
		}
	}
}

func (u *usage) total() ai.Usage {
	n := func(p *int) int {
		if p == nil {
			return 0
		}
		return *p
	}
	return ai.Usage{InputTokens: n(u.Input) + n(u.CacheRead) + n(u.CacheWrite), OutputTokens: n(u.Output)}
}

// open is a content block while it comes in.
type open struct {
	block                  object
	text, signature, input strings.Builder
}

// Generate implements ai.Provider.
func (c *client) Generate(ctx context.Context, req ai.Request) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		body, err := newRequest(req)
		if err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		header := http.Header{"Anthropic-Version": {version}}
		if c.api.Key != "" {
			header.Set("X-Api-Key", c.api.Key)
		}
		var spent ai.Usage
		for dropped, again := false, false; ; {
			step, err := c.ask(ctx, header, body, yield)
			switch {
			case errors.Is(err, errSchema) && !again:
				// The same request can succeed, and was paid for.
				again, spent = true, step.Usage
				continue
			case boundElsewhere(err) && !dropped:
				// ponytail: each later step of the conversation is refused once too; keep the
				// choice in Native if that round trip matters.
				slog.WarnContext(ctx, "ai: the instructions, the tools or the messages of a conversation changed: Claude goes on without its earlier reasoning", "agent", req.Agent, "model", req.Model)
				dropped = true
				header.Set("Anthropic-Beta", bindingBeta)
				body.Thinking = object{"type": "adaptive", "block_binding": object{"prefix_mismatch_behavior": "drop_block"}}
				continue
			case err != nil:
				yield(ai.Chunk{}, err)
			case step != nil:
				step.Usage.InputTokens += spent.InputTokens
				step.Usage.OutputTokens += spent.OutputTokens
				yield(ai.Chunk{Done: step}, nil)
			}
			return
		}
	}
}

// boundElsewhere reports whether the API refused reasoning because something before it
// changed. Only the message of the error says so.
func boundElsewhere(err error) bool {
	e, ok := errors.AsType[*ai.Error](err)
	return ok && errors.Is(e, ai.ErrRejected) && strings.Contains(e.Detail, "bound to a different conversation")
}

// ask sends the request once and yields the text. The step is nil when the stream was cut or
// the caller stopped the loop, and has only its usage along with errSchema.
func (c *client) ask(ctx context.Context, header http.Header, body *request, yield func(ai.Chunk, error) bool) (*ai.Step, error) {
	blocks := map[int]*open{}
	var tokens usage
	var stop string
	for data, err := range c.api.Stream(ctx, "/v1/messages", header, body) {
		if err != nil {
			return nil, err
		}
		var e event
		if err := json.Unmarshal(data, &e); err != nil {
			return nil, &ai.Error{Detail: "Anthropic sent an event of another shape", Err: err}
		}
		switch e.Type {
		case "error":
			return nil, c.api.Failed(0, e.Error)
		case "message_start":
			tokens.merge(e.Message.Usage)
		case "content_block_start":
			blocks[e.Index] = &open{block: e.ContentBlock}
		case "content_block_delta":
			b := blocks[e.Index]
			if b == nil {
				continue
			}
			b.text.WriteString(e.Delta.Text + e.Delta.Thinking)
			b.signature.WriteString(e.Delta.Signature)
			b.input.WriteString(e.Delta.PartialJSON)
			if e.Delta.Text != "" && !yield(ai.Chunk{Text: e.Delta.Text}, nil) {
				return nil, nil
			}
		case "message_delta":
			tokens.merge(e.Usage)
			if e.Delta.StopReason != "" {
				stop = e.Delta.StopReason
			}
		case "message_stop":
			step, err := finish(blocks, stop)
			step.Usage = tokens.total()
			return step, err
		}
	}
	return nil, nil
}

func finish(blocks map[int]*open, stop string) (*ai.Step, error) {
	step := &ai.Step{}
	switch stop {
	case "end_turn", "stop_sequence":
		step.Finish = ai.FinishStop
	case "tool_use":
		step.Finish = ai.FinishToolCalls
	case "max_tokens", "model_context_window_exceeded":
		step.Finish = ai.FinishLength
	case "refusal":
		step.Finish = ai.FinishRefusal
	case "schema_enforcement_failed":
		return step, errSchema
	default: // an answer that may be incomplete must not pass for a finished one
		return step, &ai.Error{Detail: fmt.Sprintf("Anthropic stopped for an unknown reason: %.50q", stop)}
	}
	var text strings.Builder
	var native []object
	for _, i := range slices.Sorted(maps.Keys(blocks)) {
		b := blocks[i]
		switch kind, _ := b.block["type"].(string); kind {
		case "text", "thinking":
			start, _ := b.block[kind].(string)
			b.block[kind] = start + b.text.String()
			if kind == "text" {
				text.WriteString(start + b.text.String())
				if strings.TrimSpace(start+b.text.String()) == "" {
					continue
				}
			} else if b.signature.Len() > 0 {
				b.block["signature"] = b.signature.String()
			}
		case "tool_use":
			call := ai.Call{Input: jsontext.Value(b.input.String())}
			call.ID, _ = b.block["id"].(string)
			call.Name, _ = b.block["name"].(string)
			step.Message.Calls = append(step.Message.Calls, call)
			if len(call.Input) > 0 {
				b.block["input"] = inputObject(call.Input)
				if !call.Input.IsValid() {
					b.block["input"] = object{}
				}
			}
		}
		native = append(native, b.block)
	}
	step.Message.Text = text.String()
	if len(native) > 0 {
		data, err := json.Marshal(native, json.Deterministic(true))
		if err != nil {
			return step, err
		}
		step.Message.Native, step.Message.NativeTo = data, Name
	}
	return step, nil
}

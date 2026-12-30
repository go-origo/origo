package mcp

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// Resource defines an MCP resource exposed via resources/list and resources/read.
type Resource struct {
	// URI uniquely identifies the resource.
	URI string `json:"uri"`
	// Name is a human-readable display name for the resource.
	Name string `json:"name"`
	// Description explains the purpose or contents of the resource.
	Description string `json:"description,omitzero"`
	// MIMEType is the resource's MIME media type when known.
	MIMEType string `json:"mimeType,omitzero"`
	// Read returns the resource contents when requested by resources/read.
	Read func(context.Context) ([]ResourceContent, error) `json:"-"`
}

// ResourceContent represents a text or base64-encoded binary item returned by resources/read.
type ResourceContent struct {
	// URI identifies this content item; defaults to the parent resource URI when empty.
	URI string `json:"uri"`
	// MIMEType is the MIME media type of this content item when known.
	MIMEType string `json:"mimeType,omitzero"`
	// Text holds UTF-8 textual content. Mutually exclusive with Blob.
	Text string `json:"text,omitzero"`
	// Blob holds base64-encoded binary content. Mutually exclusive with Text.
	Blob string `json:"blob,omitzero"`
}

// Prompt defines an MCP prompt template exposed via prompts/list and prompts/get.
type Prompt struct {
	// Name uniquely identifies the prompt.
	Name string `json:"name"`
	// Description explains what the prompt generates or guides.
	Description string `json:"description,omitzero"`
	// Arguments lists the named parameters accepted by prompts/get.
	Arguments []PromptArgument `json:"arguments,omitzero"`
	// Get renders the prompt messages for the supplied argument map.
	Get func(context.Context, map[string]string) (*PromptResult, error) `json:"-"`
}

// PromptArgument describes an argument accepted by a Prompt.
type PromptArgument struct {
	// Name is the argument key in prompts/get params.arguments.
	Name string `json:"name"`
	// Description explains how the argument affects the rendered prompt.
	Description string `json:"description,omitzero"`
	// Required reports whether callers must supply a non-empty value for this argument.
	Required bool `json:"required,omitzero"`
}

// PromptContent represents the content payload inside a PromptMessage.
type PromptContent struct {
	// Type is the MCP content type (for example, "text").
	Type string `json:"type"`
	// Text holds the text content when Type is "text".
	Text string `json:"text"`
}

// PromptMessage represents a single role-attributed message in a PromptResult.
type PromptMessage struct {
	// Role identifies the speaker (typically "user" or "assistant").
	Role string `json:"role"`
	// Content holds the message payload.
	Content PromptContent `json:"content"`
}

// PromptResult is the response returned by prompts/get.
type PromptResult struct {
	// Description optionally describes the rendered prompt.
	Description string `json:"description,omitzero"`
	// Messages lists the ordered prompt messages.
	Messages []PromptMessage `json:"messages"`
}

type (
	resourceList struct {
		Resources []Resource `json:"resources"`
	}
	resourceContentWire struct {
		URI      string  `json:"uri"`
		MIMEType string  `json:"mimeType,omitzero"`
		Text     *string `json:"text,omitzero"`
		Blob     *string `json:"blob,omitzero"`
	}
	resourceReadResult struct {
		Contents []resourceContentWire `json:"contents"`
	}
	promptList struct {
		Prompts []Prompt `json:"prompts"`
	}
)

func (s *Server) attachResourcesAndPrompts() error {
	s.resources = make(map[string]Resource, len(s.cfg.Resources))
	resInfos := make([]Resource, 0, len(s.cfg.Resources))
	for _, r := range s.cfg.Resources {
		if r.URI == "" {
			return errors.New("mcp: resource has empty URI")
		}
		if r.Read == nil {
			return fmt.Errorf("mcp: resource %q has nil Read function", r.URI)
		}
		if _, dup := s.resources[r.URI]; dup {
			return fmt.Errorf("mcp: duplicate resource URI %q", r.URI)
		}
		s.resources[r.URI] = r
		resInfos = append(resInfos, r)
	}
	slices.SortFunc(resInfos, func(a, b Resource) int { return strings.Compare(a.URI, b.URI) })
	encodedRes, err := channel.MarshalJSON(resourceList{Resources: resInfos}, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("mcp: resources/list: %w", err)
	}
	s.resourcesList = encodedRes

	s.prompts = make(map[string]Prompt, len(s.cfg.Prompts))
	promptInfos := make([]Prompt, 0, len(s.cfg.Prompts))
	for _, p := range s.cfg.Prompts {
		if p.Name == "" {
			return errors.New("mcp: prompt has empty Name")
		}
		if p.Get == nil {
			return fmt.Errorf("mcp: prompt %q has nil Get function", p.Name)
		}
		if _, dup := s.prompts[p.Name]; dup {
			return fmt.Errorf("mcp: duplicate prompt name %q", p.Name)
		}
		cp := p
		cp.Arguments = slices.Clone(p.Arguments)
		s.prompts[p.Name] = cp
		promptInfos = append(promptInfos, cp)
	}
	slices.SortFunc(promptInfos, func(a, b Prompt) int { return strings.Compare(a.Name, b.Name) })
	encodedPrompts, err := channel.MarshalJSON(promptList{Prompts: promptInfos}, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("mcp: prompts/list: %w", err)
	}
	s.promptsList = encodedPrompts
	return nil
}

func (s *Server) readResource(ctx context.Context, params jsontext.Value) (jsontext.Value, *rpcError) {
	var p struct {
		URI string `json:"uri"`
	}
	if len(bytes.TrimSpace(params)) == 0 || channel.UnmarshalJSON(params, &p) != nil || p.URI == "" {
		return nil, errInvalidParams
	}
	res, ok := s.resources[p.URI]
	if !ok {
		return nil, &rpcError{Code: -32002, Message: "unknown resource"}
	}
	items, failure := runCallback(ctx, s, "resources/read", res.URI, res.Read)
	if failure != nil {
		return nil, failure
	}
	contents := make([]resourceContentWire, 0, len(items))
	for _, item := range items {
		if item.Text != "" && item.Blob != "" {
			return nil, s.fail(ctx, "resources/read", res.URI, errors.New("a resource content has both Text and Blob"))
		}
		uri := item.URI
		if uri == "" {
			uri = res.URI
		}
		mimeType := item.MIMEType
		if mimeType == "" {
			mimeType = res.MIMEType
		}
		wire := resourceContentWire{URI: uri, MIMEType: mimeType}
		if item.Blob != "" {
			blob := item.Blob
			wire.Blob = &blob
		} else {
			txt := item.Text
			wire.Text = &txt
		}
		contents = append(contents, wire)
	}
	return s.encodeResult(ctx, "resources/read", res.URI, resourceReadResult{Contents: contents})
}

func (s *Server) getPrompt(ctx context.Context, params jsontext.Value) (jsontext.Value, *rpcError) {
	var p struct {
		Name      string            `json:"name"`
		Arguments map[string]string `json:"arguments"`
	}
	if len(bytes.TrimSpace(params)) == 0 || channel.UnmarshalJSON(params, &p) != nil || p.Name == "" {
		return nil, errInvalidParams
	}
	pr, ok := s.prompts[p.Name]
	if !ok {
		return nil, &rpcError{Code: -32602, Message: "unknown prompt"}
	}
	for _, arg := range pr.Arguments {
		if arg.Required && p.Arguments[arg.Name] == "" {
			return nil, &rpcError{Code: -32602, Message: fmt.Sprintf("missing required argument %q", arg.Name)}
		}
	}
	args := p.Arguments
	if args == nil {
		args = map[string]string{}
	}
	res, failure := runCallback(ctx, s, "prompts/get", pr.Name, func(ctx context.Context) (*PromptResult, error) {
		return pr.Get(ctx, args)
	})
	if failure != nil {
		return nil, failure
	}
	if res == nil {
		return nil, s.fail(ctx, "prompts/get", pr.Name, errors.New("the prompt returned no result"))
	}
	if res.Messages == nil {
		cp := *res
		cp.Messages = []PromptMessage{}
		res = &cp
	}
	return s.encodeResult(ctx, "prompts/get", pr.Name, res)
}

// callbackContext returns ctx carrying the app, for a callback that is not an
// invocation: modules, core.Now and origo.Report read it there.
func (s *Server) callbackContext(ctx context.Context) context.Context {
	return s.built.AppContext(channel.Key{}, ctx)
}

// fail reports err, which the client sees as an internal error.
func (s *Server) fail(ctx context.Context, method, name string, err error) *rpcError {
	core.ReportFailure(channel.Key{}, s.callbackContext(ctx), "MCP callback failed", err, "channel", "mcp", "method", method, "name", name)
	return &rpcError{Code: -32603, Message: "internal error"}
}

// encodeResult encodes what a callback returned.
func (s *Server) encodeResult(ctx context.Context, method, name string, v any) (jsontext.Value, *rpcError) {
	b, err := channel.MarshalJSON(v, json.Deterministic(true))
	if err != nil {
		return nil, s.fail(ctx, method, name, err)
	}
	return b, nil
}

func runCallback[T any](ctx context.Context, s *Server, method, name string, run func(context.Context) (T, error)) (out T, failure *rpcError) {
	ctx = s.callbackContext(ctx)
	defer func() {
		if p := recover(); p != nil {
			failure = s.fail(ctx, method, name, core.Recovered(channel.Key{}, p))
		}
	}()
	out, err := run(ctx)
	if err != nil {
		return out, s.fail(ctx, method, name, err)
	}
	return out, nil
}

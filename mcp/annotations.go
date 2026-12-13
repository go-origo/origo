package mcp

import (
	"errors"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// ToolAnnotations are the tool hints of MCP 2025-03-26, set on a command or a
// branch with MCP("todo_delete", mcp.Annotations(mcp.ToolAnnotations{...})). Clients must
// treat them as untrusted hints, never as a security boundary. A nil hint is
// left out of tools/list, so the client applies the spec default noted on each
// field: write DestructiveHint: new(false) to state that a tool is not destructive.
type ToolAnnotations struct {
	// Title is a human-readable name for the tool. On a branch it applies to every tool in it.
	Title string `json:"title,omitzero"`
	// ReadOnlyHint says the tool does not modify its environment (default false).
	ReadOnlyHint *bool `json:"readOnlyHint,omitzero"`
	// DestructiveHint says the tool may destroy or overwrite data (default true).
	// It is meaningful only when ReadOnlyHint is false.
	DestructiveHint *bool `json:"destructiveHint,omitzero"`
	// IdempotentHint says repeated calls with the same arguments have no further effect (default false).
	IdempotentHint *bool `json:"idempotentHint,omitzero"`
	// OpenWorldHint says the tool reaches entities outside a closed domain, such as the web (default true).
	OpenWorldHint *bool `json:"openWorldHint,omitzero"`
}

type annotationsKey struct{}

// Annotations sets the tool hints of a command or a branch:
// MCP("todo_delete", mcp.Annotations(mcp.ToolAnnotations{DestructiveHint: new(true)})).
func Annotations(a ToolAnnotations) core.MCPOption {
	return core.NewMCPOption(channel.Key{}, annotationsKey{}, a)
}

func readAnnotations(cmd *core.Info) (*ToolAnnotations, error) {
	a, ok := channel.Setting[ToolAnnotations](cmd, annotationsKey{})
	if !ok {
		return nil, nil
	}
	if a == (ToolAnnotations{}) {
		return nil, errors.New("mcp.Annotations sets no hint or title")
	}
	if isTrue(a.ReadOnlyHint) && isTrue(a.DestructiveHint) {
		return nil, errors.New("mcp.Annotations: a read-only tool cannot be destructive")
	}
	return &a, nil
}

func isTrue(b *bool) bool { return b != nil && *b }

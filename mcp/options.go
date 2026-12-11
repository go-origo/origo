package mcp

import "github.com/go-origo/origo/core"

// MCPOptions adds the MCP settings to an App's chains as methods. Embed it
// next to core.Core:
//
//	type App struct {
//		core.Core[App]
//		mcp.MCPOptions[App]
//	}
//
//	app.MCP("todo_list").ToolAnnotations(mcp.ToolAnnotations{ReadOnlyHint: new(true)}).Command(list)
//
// Apps built on core.App can use Set(mcp.Annotations, ...) instead.
type MCPOptions[S any] struct{ core.Ext[S] }

// ToolAnnotations sets the MCP tool hints of the command or branch; see the Annotations key.
func (o *MCPOptions[S]) ToolAnnotations(a ToolAnnotations) *S { return o.Set(Annotations, a) }

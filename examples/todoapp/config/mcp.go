package config

import (
	"context"
	"encoding/json/v2"
	"fmt"

	"github.com/go-origo/origo/examples/todoapp/todos"
	"github.com/go-origo/origo/mcp"
)

// MCPResources exposes todo data as MCP resources.
func MCPResources(todo *todos.Service) []mcp.Resource {
	return []mcp.Resource{
		{
			URI:         "todo://summary",
			Name:        "Todo Summary",
			Description: "Live count of todos stored in todoapp.",
			MIMEType:    "application/json",
			Read: func(ctx context.Context) ([]mcp.ResourceContent, error) {
				sum, err := todo.Summarize(ctx, todos.SummaryInput{Build: todos.BuildInfo{Version: "0.4.0"}})
				if err != nil {
					return nil, err
				}
				return []mcp.ResourceContent{{
					URI:      "todo://summary",
					MIMEType: "application/json",
					Text:     fmt.Sprintf(`{"version":%q,"count":%d}`, sum.Version, sum.Count),
				}}, nil
			},
		},
		{
			URI:         "todo://status",
			Name:        "Runtime Status",
			Description: "Build metadata, store backend, sweep count, and lazy init state.",
			MIMEType:    "application/json",
			Read: func(ctx context.Context) ([]mcp.ResourceContent, error) {
				st, err := todo.OpsStatus(ctx, todos.OpsStatusInput{Build: todos.BuildInfo{Version: "0.4.0"}})
				if err != nil {
					return nil, err
				}
				raw, err := json.Marshal(st)
				if err != nil {
					return nil, err
				}
				return []mcp.ResourceContent{{
					URI:      "todo://status",
					MIMEType: "application/json",
					Text:     string(raw),
				}}, nil
			},
		},
	}
}

// MCPPrompts lists the MCP prompt templates.
func MCPPrompts() []mcp.Prompt {
	return []mcp.Prompt{{
		Name:        "plan_todos",
		Description: "Suggest how to inspect and prioritize todos.",
		Arguments:   []mcp.PromptArgument{{Name: "focus", Description: "Optional focus area"}},
		Get: func(_ context.Context, args map[string]string) (*mcp.PromptResult, error) {
			focus := args["focus"]
			if focus == "" {
				focus = "all open items"
			}
			return &mcp.PromptResult{
				Description: "Prioritize todos",
				Messages: []mcp.PromptMessage{{
					Role:    "user",
					Content: mcp.PromptContent{Type: "text", Text: "Use todo_list and todo_summary to review " + focus + "."},
				}},
			}, nil
		},
	}}
}

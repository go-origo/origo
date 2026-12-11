package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
)

func noopTool(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func listTools(t *testing.T, register func(*core.App)) map[string]json.RawMessage {
	t.Helper()
	var out bytes.Buffer
	srv := mcp.New(mcp.Config{In: strings.NewReader(listReq + "\n"), Out: &out})
	app := boot.New(core.App{}, srv)
	register(app)
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	if done, err := srv.Main(channel.Key{}, context.Background(), []string{"mcp"}); !done || err != nil {
		t.Fatalf("Main = %v, %v", done, err)
	}
	var res struct {
		Result struct {
			Tools []struct {
				Name        string          `json:"name"`
				Annotations json.RawMessage `json:"annotations"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	got := map[string]json.RawMessage{}
	for _, tool := range res.Result.Tools {
		got[tool.Name] = tool.Annotations
	}
	return got
}

func TestToolAnnotations(t *testing.T) {
	got := listTools(t, func(app *core.App) {
		app.MCP("plain").Command(noopTool)
		app.MCP("read").Set(mcp.Annotations, mcp.ToolAnnotations{Title: "Read things", ReadOnlyHint: new(true)}).Command(noopTool)
		app.MCP("update").Set(mcp.Annotations, mcp.ToolAnnotations{
			DestructiveHint: new(false), IdempotentHint: new(true), OpenWorldHint: new(false),
		}).Command(noopTool)
		admin := app.MCP("admin").Set(mcp.Annotations, mcp.ToolAnnotations{OpenWorldHint: new(false)}).Branch()
		admin.MCP("purge").Command(noopTool)
		admin.MCP("stats").Set(mcp.Annotations, mcp.ToolAnnotations{ReadOnlyHint: new(true)}).Command(noopTool)
	})
	for name, want := range map[string]string{
		"plain":       ``,
		"read":        `{"title":"Read things","readOnlyHint":true}`,
		"update":      `{"destructiveHint":false,"idempotentHint":true,"openWorldHint":false}`,
		"admin_purge": `{"openWorldHint":false}`,
		"admin_stats": `{"readOnlyHint":true}`,
	} {
		raw, ok := got[name]
		if !ok {
			t.Errorf("tool %q missing from tools/list: %v", name, got)
			continue
		}
		if string(raw) != want {
			t.Errorf("%s annotations = %s, want %s", name, raw, want)
		}
	}
}

func TestToolAnnotationsRejectedAtBuild(t *testing.T) {
	for name, value := range map[string]any{
		"wrong type":            map[string]bool{"readOnlyHint": true},
		"pointer":               &mcp.ToolAnnotations{ReadOnlyHint: new(true)},
		"empty":                 mcp.ToolAnnotations{},
		"read-only destructive": mcp.ToolAnnotations{ReadOnlyHint: new(true), DestructiveHint: new(true)},
	} {
		t.Run(name, func(t *testing.T) {
			app := boot.New(core.App{}, mcp.New(mcp.Config{}))
			app.MCP("x").Set(mcp.Annotations, value).Command(noopTool)
			if err := app.Build(); err == nil || !strings.Contains(err.Error(), "mcp.Annotations") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

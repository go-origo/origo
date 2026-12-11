package mcp_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
)

type optionsApp struct {
	core.Core[optionsApp]
	mcp.MCPOptions[optionsApp]
}

func TestMCPOptionsMethod(t *testing.T) {
	var out bytes.Buffer
	srv := mcp.New(mcp.Config{In: strings.NewReader(listReq + "\n"), Out: &out})
	app := boot.New(optionsApp{}, srv)
	app.MCP("read").ToolAnnotations(mcp.ToolAnnotations{ReadOnlyHint: new(true)}).Command(noopTool)
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	if done, err := srv.Main(channel.Key{}, context.Background(), []string{"mcp"}); !done || err != nil {
		t.Fatalf("Main = %v, %v", done, err)
	}
	if !strings.Contains(out.String(), `"annotations":{"readOnlyHint":true}`) {
		t.Fatalf("tools/list = %s", out.String())
	}
}

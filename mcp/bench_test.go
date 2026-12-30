package mcp_test

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
)

func BenchmarkHTTPTools(b *testing.B) {
	h := httpServer(b, mcp.Config{})
	for _, tc := range []struct{ name, body string }{
		{"List", listReq},
		{"Call", callReq("echo", `{"name":"demo"}`)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if w := post(h, tc.body); w.Code != http.StatusOK {
					b.Fatalf("status = %d", w.Code)
				}
			}
		})
	}
}

func BenchmarkHTTPStateless(b *testing.B) {
	h := httpServer(b, mcp.Config{})
	body := statelessReq("tools/call", `"name":"echo","arguments":{"name":"demo"}`)
	b.ReportAllocs()
	for b.Loop() {
		if w := post(h, body, statelessHeaders("tools/call", "echo")...); w.Code != http.StatusOK {
			b.Fatalf("status = %d", w.Code)
		}
	}
}

func BenchmarkHTTPDiscovery(b *testing.B) {
	for _, n := range []int{10, 100, 1000} {
		var cfg mcp.Config
		for i := range n {
			cfg.Resources = append(cfg.Resources, mcp.Resource{
				URI: fmt.Sprintf("mem://item/%d", i), Name: "Item",
				Read: func(context.Context) ([]mcp.ResourceContent, error) { return nil, nil },
			})
			cfg.Prompts = append(cfg.Prompts, mcp.Prompt{
				Name: fmt.Sprintf("prompt_%d", i), Description: "Describe this item",
				Get: func(context.Context, map[string]string) (*mcp.PromptResult, error) { return nil, nil },
			})
		}
		app := boot.New(core.App{}, mcp.New(cfg))
		for i := range n {
			app.MCP(fmt.Sprintf("echo_%d", i)).Command(echo)
		}
		if err := app.Build(); err != nil {
			b.Fatal(err)
		}
		h, err := mcp.Handler(app)
		if err != nil {
			b.Fatal(err)
		}
		for _, kind := range []string{"tools", "resources", "prompts"} {
			b.Run(fmt.Sprintf("%s/%d", kind, n), func(b *testing.B) {
				body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"%s/list"}`, kind)
				var reply struct {
					Result map[string][]jsontext.Value `json:"result"`
				}
				if err := channel.UnmarshalJSON(post(h, body).Body.Bytes(), &reply); err != nil {
					b.Fatal(err)
				}
				if got := len(reply.Result[kind]); got != n {
					b.Fatalf("got %d %s, want %d", got, kind, n)
				}
				b.ReportAllocs()
				for b.Loop() {
					if w := post(h, body); w.Code != http.StatusOK {
						b.Fatalf("unexpected response: %d %s", w.Code, w.Body)
					}
				}
			})
		}
	}
}

package mcp_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/mcp"
)

type streamIn struct {
	N int `json:"n"`
}

type streamItem struct {
	I int `json:"i"`
}

type streamGone struct{ core.NotFound[streamGone] }

func streamServer(t *testing.T, cfg mcp.Config) *core.App {
	t.Helper()
	srv := mcp.New(cfg)
	app := boot.New(core.App{}, srv)
	app.MCP("count").Stream(func(_ context.Context, in streamIn, s *core.Stream[streamItem]) core.Err[streamGone] {
		for i := range in.N {
			if err := s.Send(streamItem{i}); err != nil {
				return err
			}
		}
		if in.N == 3 {
			return streamGone{}
		}
		return nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	return app
}

func streamCall(t *testing.T, cfg mcp.Config, args string) (toolOut, json.RawMessage) {
	t.Helper()
	srv := streamServer(t, cfg)
	h, err := mcp.Handler(srv)
	if err != nil {
		t.Fatal(err)
	}
	b := post(h, callReq("count", args)).Body.Bytes()
	var r struct {
		Result struct {
			Structured json.RawMessage `json:"structuredContent"`
		} `json:"result"`
	}
	_ = json.Unmarshal(b, &r)
	return callTool(t, b), r.Result.Structured
}

func TestStreamToolAggregates(t *testing.T) {
	out, structured := streamCall(t, mcp.Config{}, `{"n":2}`)
	want := `{"items":[{"i":0},{"i":1}]}`
	if out.IsError || out.Content[0].Text != want || string(structured) != want {
		t.Fatalf("got %+v structured=%s", out, structured)
	}
	out, _ = streamCall(t, mcp.Config{}, `{"n":0}`)
	if out.Content[0].Text != `{"items":[]}` {
		t.Fatalf("empty stream: %+v", out)
	}
}

func TestStreamToolError(t *testing.T) {
	out, _ := streamCall(t, mcp.Config{}, `{"n":3}`)
	if !out.IsError {
		t.Fatalf("got %+v", out)
	}
}

func TestStreamToolMaxItems(t *testing.T) {
	out, _ := streamCall(t, mcp.Config{MaxStreamItems: 2}, `{"n":2}`)
	if out.IsError {
		t.Fatalf("at the limit: %+v", out)
	}
	out, _ = streamCall(t, mcp.Config{MaxStreamItems: 2}, `{"n":5}`)
	if !out.IsError || !strings.Contains(out.Content[0].Text, "more than 2 items") {
		t.Fatalf("over the limit: %+v", out)
	}
}

func TestStreamToolMaxItemsValidation(t *testing.T) {
	err := boot.New(core.App{}, mcp.New(mcp.Config{MaxStreamItems: -1})).Build()
	if err == nil || !strings.Contains(err.Error(), "MaxStreamItems must be nonnegative") {
		t.Fatalf("Build() = %v", err)
	}
}

func TestStreamToolOutputSchema(t *testing.T) {
	srv := streamServer(t, mcp.Config{})
	h, err := mcp.Handler(srv)
	if err != nil {
		t.Fatal(err)
	}
	var r struct {
		Result struct {
			Tools []struct {
				OutputSchema struct {
					Type       string
					Required   []string
					Defs       json.RawMessage `json:"$defs"`
					Properties map[string]struct {
						Type  string
						Items json.RawMessage
					}
				} `json:"outputSchema"`
			}
		}
	}
	if err := json.Unmarshal(post(h, listReq).Body.Bytes(), &r); err != nil || len(r.Result.Tools) != 1 {
		t.Fatal(err)
	}
	s := r.Result.Tools[0].OutputSchema
	items := s.Properties["items"]
	if s.Type != "object" || len(s.Required) != 1 || s.Required[0] != "items" || items.Type != "array" || !strings.Contains(string(items.Items), `streamItem`) || !strings.Contains(string(s.Defs), `"i"`) {
		t.Fatalf("outputSchema = %+v", s)
	}
}

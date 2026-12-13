package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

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

func streamServer(t testing.TB, cfg mcp.Config) *core.App {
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

func BenchmarkStreamTool(b *testing.B) {
	h, err := mcp.Handler(streamServer(b, mcp.Config{}))
	if err != nil {
		b.Fatal(err)
	}
	for _, n := range []int{10, 1000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			body := callReq("count", fmt.Sprintf(`{"n":%d}`, n))
			b.ReportAllocs()
			for b.Loop() {
				if w := post(h, body); w.Body.Len() < n || !bytes.Contains(w.Body.Bytes(), []byte(`"structuredContent"`)) {
					b.Fatalf("unexpected response %s", w.Body)
				}
			}
		})
	}
}

func TestStreamToolEncoding(t *testing.T) {
	type item struct {
		Delay time.Duration `json:"delay"`
		Value float64       `json:"value"`
	}
	app := boot.New(core.App{}, mcp.New(mcp.Config{}))
	app.MCP("values").Stream(func(_ context.Context, in streamIn, s *core.Stream[item]) core.NoErrors {
		if err := s.Send(item{Delay: time.Minute}); err != nil {
			return err
		}
		if in.N > 1 {
			return s.Send(item{Value: math.NaN()})
		}
		return nil
	})
	h, err := mcp.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	ok := post(h, callReq("values", `{"n":1}`)).Body.Bytes()
	if got := callTool(t, ok); got.IsError || got.Content[0].Text != `{"items":[{"delay":"1m0s","value":0}]}` {
		t.Fatalf("duration result: %s", ok)
	}
	bad := post(h, callReq("values", `{"n":2}`)).Body.Bytes()
	if got := callTool(t, bad); !got.IsError || got.Content[0].Text != core.Internal.Message || bytes.Contains(bad, []byte("structuredContent")) {
		t.Fatalf("partial stream result: %s", bad)
	}
}

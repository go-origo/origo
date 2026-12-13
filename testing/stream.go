package origotest

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

type streamOutcome struct {
	items []any
	end   normalizedOutcome
	// partial is true when the channel can't report the items sent before a failure (MCP).
	partial bool
}

// StreamParity runs the stream cmd with in through Call and every channel (HTTP
// SSE, CLI NDJSON, MCP aggregate) the command is bound to and enabled on c,
// failing t if any channel sends different items or ends differently from Call.
// MCP drops the items of a failed stream, so only its failure is compared.
func StreamParity[I, T any](t testing.TB, c *Client, cmd *core.StreamCommand[I, T], in I, opts ...ParityOption) {
	t.Helper()
	if c == nil || cmd == nil {
		t.Fatal("origotest.StreamParity: client and command must not be nil")
	}
	pc := parityConfig{ctx: t.Context()}
	for _, opt := range opts {
		if opt != nil {
			opt(&pc)
		}
	}
	callCtx := pc.ctx
	for _, extra := range pc.inputs {
		callCtx = extra.apply(callCtx)
	}

	info := cmd.Info()
	var want streamOutcome
	for item, err := range cmd.Call(callCtx, in) {
		if err != nil {
			want.end = normalizeCallOutcome(c, info, nil, err)
			break
		}
		val, err := normalizeJSONValue(item)
		if err != nil {
			t.Fatalf("origotest.StreamParity: Call item can't be JSON: %v", err)
		}
		want.items = append(want.items, val)
	}

	idx := indexInputs(t, in, pc.inputs)
	checked := 0
	if view, ok := info.For("http"); ok && c.httpHandler != nil {
		checked++
		compareStream(t, "http", want, c.sseOutcome(t, runHTTPParity(pc.ctx, t, c, info, view, idx)))
	}
	if view, ok := info.For("cli"); ok && c.hasCLI {
		checked++
		compareStream(t, "cli", want, ndjsonOutcome(t, runCLIParity(pc.ctx, t, c, info, view, idx)))
	}
	if view, ok := info.For("mcp"); ok && c.mcpHandler != nil {
		checked++
		compareStream(t, "mcp", want, mcpStreamOutcome(t, runMCPParity(pc.ctx, t, c, info, view, idx)))
	}
	if checked == 0 {
		t.Fatalf("origotest.StreamParity: command %s has no enabled HTTP, CLI, or MCP channel to check", info.String())
	}
}

func (c *Client) sseOutcome(t testing.TB, r *Result) streamOutcome {
	t.Helper()
	if r.Err != nil {
		return streamOutcome{end: normalizeResultOutcome(t, r)}
	}
	var out streamOutcome
	done := false
	for block := range strings.SplitSeq(string(r.Body), "\n\n") {
		var event, data string
		for line := range strings.SplitSeq(block, "\n") {
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				event = v
			} else if v, ok := strings.CutPrefix(line, "data: "); ok {
				data = v
			}
		}
		switch event {
		case "":
		case "item":
			out.items = append(out.items, decodeItem(t, "http", []byte(data)))
		case "error":
			var p struct {
				Status int `json:"status"`
			}
			if err := channel.UnmarshalJSON([]byte(data), &p); err != nil {
				t.Fatalf("origotest.StreamParity: http error event isn't JSON: %q", data)
			}
			ce := c.decodeHTTPProblem(p.Status, "application/problem+json", []byte(data))
			out.end = normalizeResultOutcome(t, &Result{Channel: "http", Err: ce})
			return out
		case "done":
			done = true
		default:
			t.Fatalf("origotest.StreamParity: http sent unknown event %q", event)
		}
	}
	if !done {
		t.Errorf("origotest.StreamParity: http stream ended without a done event")
	}
	return out
}

func ndjsonOutcome(t testing.TB, r *Result) streamOutcome {
	t.Helper()
	var out streamOutcome
	for line := range bytes.SplitSeq(r.Body, []byte("\n")) {
		if len(bytes.TrimSpace(line)) > 0 {
			out.items = append(out.items, decodeItem(t, "cli", line))
		}
	}
	if r.Err != nil {
		out.end = normalizeResultOutcome(t, &Result{Channel: "cli", Err: r.Err})
	}
	return out
}

func mcpStreamOutcome(t testing.TB, r *Result) streamOutcome {
	t.Helper()
	if r.Err != nil {
		return streamOutcome{end: normalizeResultOutcome(t, r), partial: true}
	}
	var body struct {
		Items []jsontext.Value `json:"items"`
	}
	if err := channel.UnmarshalJSON(r.Body, &body); err != nil {
		t.Fatalf("origotest.StreamParity: mcp result isn't {\"items\":[...]}: %q", r.Body)
	}
	var out streamOutcome
	for _, item := range body.Items {
		out.items = append(out.items, decodeItem(t, "mcp", item))
	}
	return out
}

func decodeItem(t testing.TB, ch string, data []byte) any {
	t.Helper()
	var v any
	if err := channel.UnmarshalJSON(data, &v); err != nil {
		t.Fatalf("origotest.StreamParity: %s sent an item that isn't JSON: %q", ch, data)
	}
	return v
}

func compareStream(t testing.TB, ch string, want, got streamOutcome) {
	t.Helper()
	compareOutcome(t, ch, want.end, got.end)
	if got.partial && want.end.isErr {
		return
	}
	if len(want.items) == 0 && len(got.items) == 0 {
		return
	}
	if !reflect.DeepEqual(got.items, want.items) {
		gotJSON, _ := channel.MarshalJSON(got.items, json.Deterministic(true))
		wantJSON, _ := channel.MarshalJSON(want.items, json.Deterministic(true))
		t.Errorf("stream parity %s vs Call: items mismatch:\n  %s: %s\n  Call: %s", ch, ch, gotJSON, wantJSON)
	}
}

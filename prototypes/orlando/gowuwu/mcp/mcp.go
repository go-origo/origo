// Package mcp is a STUB of an MCP channel: it answers tools/list and tools/call as plain
// JSON-RPC, on stdin/stdout ("todoapp mcp") or through MCPHandler. It has no initialize,
// sessions, Origin checks or streaming. It uses only gowuwu's public API, and doesn't know
// the web package.
package mcp

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/gowuwu/gowuwu"
)

// In and Out are used by "todoapp mcp".
var (
	In  io.Reader = os.Stdin
	Out io.Writer = os.Stdout
)

// Tools adds .MCP. It exposes nothing by itself.
type Tools[S any] struct{ gowuwu.Ext[S] }

// MCP makes this command a tool.
func (t *Tools[S]) MCP(hints ...Hint) *S { return t.SetCommand(tool{slices.Contains(hints, ReadOnly)}) }

// Hint tells the client something about a tool.
type Hint int

// ReadOnly says that a tool changes nothing.
const ReadOnly Hint = 1

type tool struct{ readOnly bool }

// MCPHandler serves the tools below this place over HTTP. Nothing serves it until you mount
// it, for example with app.Mount("POST /mcp", app.MCPHandler()).
func (t *Tools[S]) MCPHandler() http.Handler {
	here := t.Here()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(answer(r.Context(), here.Commands(), body, r.Header.Get))
	})
}

func (*Tools[S]) Setup(app *gowuwu.App) {
	app.Each(func(cmd *gowuwu.Command) error {
		if _, ok := cmd.Find[tool](); !ok {
			return nil
		}
		if cmd.Stream {
			return errors.New("mcp: a stream can't be a tool yet: remove .MCP()")
		}
		cmd.Expose("mcp", toolName(cmd))
		return nil
	})
	app.Ready(func() error {
		cmds := app.Commands()
		for _, cmd := range cmds {
			if a, ok := cmd.Exposed("cli"); ok && a == "mcp" && slices.ContainsFunc(cmds, isTool) {
				return fmt.Errorf("%v: \"mcp\" on the command line starts the MCP server: add .Name(\"...\")", cmd)
			}
		}
		return nil
	})
	app.Main(func(ctx context.Context, args []string) (bool, error) {
		cmds := app.Commands()
		if !slices.Equal(args, []string{"mcp"}) || !slices.ContainsFunc(cmds, isTool) {
			return false, nil
		}
		lines := bufio.NewScanner(In)
		for lines.Scan() {
			if _, err := fmt.Fprintf(Out, "%s\n", answer(ctx, cmds, lines.Bytes(), nil)); err != nil {
				return true, err
			}
		}
		return true, lines.Err()
	})
}

func isTool(cmd *gowuwu.Command) bool { _, ok := cmd.Exposed("mcp"); return ok }

func toolName(cmd *gowuwu.Command) string { return strings.ReplaceAll(cmd.Name, ".", "_") }

func answer(ctx context.Context, cmds []*gowuwu.Command, body []byte, meta func(string) string) []byte {
	var msg struct {
		ID     jsontext.Value `json:"id"`
		Method string         `json:"method"`
		Params struct {
			Name      string         `json:"name"`
			Arguments jsontext.Value `json:"arguments"`
		} `json:"params"`
	}
	reply := map[string]any{"jsonrpc": "2.0"}
	if err := json.Unmarshal(body, &msg); err != nil {
		reply["id"], reply["error"] = nil, map[string]any{"code": -32700, "message": "invalid JSON"}
	} else {
		reply["id"] = msg.ID
		switch msg.Method {
		case "tools/list":
			reply["result"] = map[string]any{"tools": list(cmds)}
		case "tools/call":
			reply["result"] = call(ctx, meta, cmds, msg.Params.Name, msg.Params.Arguments)
		default:
			reply["error"] = map[string]any{"code": -32601, "message": "unknown method"}
		}
	}
	b, _ := json.Marshal(reply, json.Deterministic(true))
	return b
}

func list(cmds []*gowuwu.Command) []any {
	tools := []any{}
	for _, cmd := range cmds {
		if isTool(cmd) {
			t, _ := cmd.Find[tool]()
			tools = append(tools, map[string]any{
				"name": toolName(cmd), "description": cmd.Doc, "inputSchema": cmd.Schema(),
				"annotations": map[string]any{"readOnlyHint": t.readOnly},
			})
		}
	}
	return tools
}

func call(ctx context.Context, meta func(string) string, cmds []*gowuwu.Command, name string, args []byte) (result map[string]any) {
	text := func(s string, isError bool) map[string]any {
		return map[string]any{"isError": isError, "content": []any{map[string]any{"type": "text", "text": s}}}
	}
	for _, cmd := range cmds {
		if !isTool(cmd) || toolName(cmd) != name {
			continue
		}
		err := cmd.Run(ctx, gowuwu.Request{Channel: "mcp", Header: meta, Read: gowuwu.ReadJSON(args, cmd.Fields)}, func(out any) error {
			b, err := gowuwu.JSON(out)
			result = text(string(b), false)
			return err
		})
		if err != nil {
			return text(err.Error(), true)
		}
		return result
	}
	return text("unknown tool", true)
}

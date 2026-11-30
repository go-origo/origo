// Package mcp is a STUB of an MCP channel: it answers tools/list and tools/call as plain
// JSON-RPC, on stdin/stdout ("todoapp mcp") or through MCPHandler. It has no initialize,
// sessions, Origin checks or streaming. It doesn't know the web package.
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
	"github.com/gowuwu/gowuwu/internal/channel"
)

// In and Out are used by "todoapp mcp".
var (
	In  io.Reader = os.Stdin
	Out io.Writer = os.Stdout
)

// Tools adds .MCP. It exposes nothing by itself.
type Tools[S any] struct{ gowuwu.Ext[S] }

// MCP makes this command a tool.
func (t *Tools[S]) MCP(hints ...Hint) *S {
	return t.Connect(channel.MCP, tool{slices.Contains(hints, ReadOnly)})
}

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
	app.Plan(channel.MCP, func(cmd *gowuwu.Command) error {
		if cmd.Stream {
			return errors.New("mcp: a stream can't be a tool yet: remove .MCP()")
		}
		for _, f := range cmd.Fields {
			if name := headerOf(f); name != "" && !f.Textual() {
				return fmt.Errorf("mcp: %s (%v) can't be read from a header: use a simple type", f.Name, f.Type)
			}
		}
		return cmd.Place(channel.MCP, toolName(cmd))
	})
	app.Ready(func() error {
		cmds := app.Commands()
		for _, cmd := range cmds {
			if cmd.Name == "mcp" && cmd.Exposed(gowuwu.CLI) && slices.ContainsFunc(cmds, isTool) {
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
			if _, err := fmt.Fprintf(Out, "%s\n", answer(ctx, cmds, lines.Bytes(), func(string) string { return "" })); err != nil {
				return true, err
			}
		}
		return true, lines.Err()
	})
}

func isTool(cmd *gowuwu.Command) bool { return cmd.Exposed(gowuwu.MCP) }

// headerOf is the HTTP header that an input field comes from, or "".
func headerOf(f gowuwu.Field) string {
	_, name, _ := channel.Tag(f.Tag, "mcp")
	return name
}

// arguments are the fields that the model can set.
func arguments(cmd *gowuwu.Command) []gowuwu.Field {
	return slices.DeleteFunc(slices.Clone(cmd.Fields), func(f gowuwu.Field) bool { return headerOf(f) != "" })
}

func toolName(cmd *gowuwu.Command) string { return strings.ReplaceAll(cmd.Name, ".", "_") }

func answer(ctx context.Context, cmds []*gowuwu.Command, body []byte, header func(string) string) []byte {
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
			reply["result"] = call(ctx, header, cmds, msg.Params.Name, msg.Params.Arguments)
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
				"name": toolName(cmd), "description": cmd.Doc, "inputSchema": gowuwu.InputSchema(arguments(cmd)),
				"annotations": map[string]any{"readOnlyHint": t.readOnly},
			})
		}
	}
	return tools
}

func call(ctx context.Context, header func(string) string, cmds []*gowuwu.Command, name string, args []byte) (result map[string]any) {
	text := func(s string, isError bool) map[string]any {
		return map[string]any{"isError": isError, "content": []any{map[string]any{"type": "text", "text": s}}}
	}
	for _, cmd := range cmds {
		if !isTool(cmd) || toolName(cmd) != name {
			continue
		}
		err := cmd.Run(ctx, channel.MCP, request(cmd, args, header), func(out any) error {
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

// request reads the headers of the HTTP request. They are empty on stdin.
func request(cmd *gowuwu.Command, args []byte, header func(string) string) channel.Request {
	read := gowuwu.ReadJSON(channel.MCP, args, arguments(cmd))
	headers := map[string]string{}
	for _, f := range cmd.Fields {
		headers[f.Name] = headerOf(f)
	}
	return channel.Request{
		Outside: func(_, name string) string { return header(name) },
		Read: func(field string) (channel.Raw, bool, error) {
			if name := headers[field]; name != "" {
				v := header(name)
				return channel.Raw{Text: []string{v}}, v != "", nil
			}
			return read(field)
		},
	}
}

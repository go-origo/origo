// Package mcp is a first version of the MCP channel: tools/list and tools/call, over HTTP and
// on stdin ("todoapp mcp"). It has no initialize, sessions or Origin checks.
package mcp

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/internal/channel"
)

type Config struct {
	In  io.Reader // default: os.Stdin
	Out io.Writer // default: os.Stdout
}

// Server is the channel. Pass it to gowuwu.New.
type Server struct {
	cfg   Config
	tools []*tool
}

func New(cfg Config) *Server {
	if cfg.In == nil {
		cfg.In = os.Stdin
	}
	if cfg.Out == nil {
		cfg.Out = os.Stdout
	}
	return &Server{cfg: cfg}
}

func (*Server) Name() string { return "mcp" }

// Handler builds the app and returns the MCP server over HTTP.
func Handler(app interface {
	Channel(channel.Key, string) (gowuwu.Channel, error)
}) (http.Handler, error) {
	ch, err := app.Channel(channel.Key{}, "mcp")
	if err != nil {
		return nil, err
	}
	s := ch.(*Server)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "the body can't be read", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(s.answer(r.Context(), body, r.Header.Values))
	}), nil
}

type tool struct {
	cmd    *gowuwu.Info
	name   string
	fields []gowuwu.Field // the arguments that a model can give
	schema *gowuwu.Schema
}

// Attach plans every tool. The core calls it once, at the end of Build.
func (s *Server) Attach(_ channel.Key, b *gowuwu.Built) error {
	for _, cmd := range b.Commands {
		t := &tool{cmd: cmd, name: cmd.Address("mcp")}
		for _, f := range cmd.For("mcp").Fields {
			if f.Normal("mcp") {
				t.fields = append(t.fields, f)
			}
		}
		schemas := b.Schemas("#/$defs/")
		t.schema = schemas.Object(t.fields)
		t.schema.Defs = schemas.Named()
		s.tools = append(s.tools, t)
	}
	return nil
}

// Main answers on stdin for "todoapp mcp".
func (s *Server) Main(_ channel.Key, ctx context.Context, args []string) (bool, error) {
	if !slices.Equal(args, []string{"mcp"}) {
		return false, nil
	}
	// Reading can't be interrupted, so it has its own goroutine: ctx must end this too. Calls
	// run here, so a running one ends before the program does.
	lines, end := make(chan []byte), make(chan error, 1)
	go func() {
		scan := bufio.NewScanner(s.cfg.In)
		scan.Buffer(nil, 1<<20)
		for scan.Scan() {
			select {
			case lines <- slices.Clone(scan.Bytes()):
			case <-ctx.Done():
				return
			}
		}
		end <- scan.Err()
	}()
	for {
		select {
		case line := <-lines:
			answer := s.answer(ctx, line, func(string) []string { return nil })
			if _, err := fmt.Fprintf(s.cfg.Out, "%s\n", answer); err != nil {
				return true, err
			}
		case err := <-end:
			return true, err
		case <-ctx.Done():
			return true, nil
		}
	}
}

type (
	request struct {
		ID     jsontext.Value `json:"id"`
		Method string         `json:"method"`
		Params struct {
			Name      string         `json:"name"`
			Arguments jsontext.Value `json:"arguments"`
		} `json:"params"`
	}
	response struct {
		Version string         `json:"jsonrpc"`
		ID      jsontext.Value `json:"id"`
		Result  jsontext.Value `json:"result,omitzero"`
		Error   *rpcError      `json:"error,omitzero"`
	}
	rpcError struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	toolList struct {
		Tools []toolInfo `json:"tools"`
	}
	toolInfo struct {
		Name        string         `json:"name"`
		Description string         `json:"description,omitzero"`
		InputSchema *gowuwu.Schema `json:"inputSchema"`
	}
	toolResult struct {
		IsError bool      `json:"isError"`
		Content []content `json:"content"`
	}
	content struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
)

func (s *Server) answer(ctx context.Context, body []byte, header func(string) []string) []byte {
	var req request
	res := response{Version: "2.0", ID: jsontext.Value("null")}
	if err := json.Unmarshal(body, &req); err != nil {
		res.Error = &rpcError{-32700, "invalid JSON"}
	} else {
		if req.ID != nil {
			res.ID = req.ID
		}
		switch req.Method {
		case "tools/list":
			list := toolList{Tools: []toolInfo{}}
			for _, t := range s.tools {
				list.Tools = append(list.Tools, toolInfo{t.name, t.cmd.Doc.Summary, t.schema})
			}
			res.Result, _ = json.Marshal(list, json.Deterministic(true))
		case "tools/call":
			res.Result, _ = json.Marshal(s.call(ctx, req.Params.Name, req.Params.Arguments, header))
		default:
			res.Error = &rpcError{-32601, "unknown method"}
		}
	}
	b, _ := json.Marshal(res)
	return b
}

func (s *Server) call(ctx context.Context, name string, args []byte, header func(string) []string) toolResult {
	text := func(s string, isError bool) toolResult {
		return toolResult{isError, []content{{"text", s}}}
	}
	i := slices.IndexFunc(s.tools, func(t *tool) bool { return t.name == name })
	if i < 0 {
		return text("unknown tool", true)
	}
	t := s.tools[i]
	var read func(string) (channel.Raw, bool, error)
	out, err := t.cmd.Run(channel.Key{}, ctx, "mcp", channel.Request{
		Outside: func(_, name string) ([]string, bool) {
			v := header(name)
			return v, len(v) > 0
		},
		Read: func(field string) (channel.Raw, bool, error) {
			if read == nil {
				var err error
				if read, err = gowuwu.ReadJSON(channel.Key{}, args, t.fields); err != nil {
					return channel.Raw{}, false, err
				}
			}
			return read(field)
		},
	})
	if err != nil {
		return text(err.Error(), true)
	}
	info := t.cmd.Output()
	if info.Result == nil {
		return text("", false)
	}
	b, err := json.Marshal(info.Of(out))
	if err != nil {
		return text(gowuwu.Internal.Message, true)
	}
	return text(string(b), false)
}

// Package mcp is the Model Context Protocol channel: every command with an MCP address is a
// tool. It speaks JSON-RPC 2.0 on stdin/stdout ("app mcp") and over HTTP (Streamable HTTP,
// POST only), either through Handler or mounted on the web server with Config.Path.
//
// Both transports reject unknown methods and invalid requests with JSON-RPC errors. HTTP also
// checks Origin (DNS rebinding) and keeps Mcp-Session-Id sessions.
package mcp

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/internal/channel"
)

const (
	protocolVersion    = "2025-03-26"
	sessionHeader      = "Mcp-Session-Id"
	maxBody            = 1 << 20
	defaultSessionTTL  = 30 * time.Minute
	defaultMaxSessions = 1 << 16
)

// Config configures the MCP channel.
type Config struct {
	In  io.Reader // default: os.Stdin
	Out io.Writer // default: os.Stdout
	// Path mounts MCP on the web server's mux. Empty means "do not mount".
	Path string
	// Name and Version are reported in serverInfo. Defaults: "gowuwu" and "0.4.0".
	Name, Version string
	// AllowedOrigins are accepted in addition to localhost, 127.0.0.1 and ::1 when an HTTP
	// request has an Origin header.
	AllowedOrigins []string
	// RequireInitialize rejects tools/list and tools/call until initialize has completed.
	RequireInitialize bool
	// SessionTTL sets idle session expiration for HTTP sessions (default: 30m).
	SessionTTL time.Duration
}

type session struct {
	id       string
	lastUsed time.Time
}

// Server is the channel. Pass it to gowuwu.New.
type Server struct {
	cfg   Config
	tools map[string]*tool
	list  jsontext.Value // the tools/list result, built once by Attach

	mu          sync.Mutex
	sessions    map[string]*list.Element
	order       *list.List // front = most recently used, back = least recently used
	maxSessions int
	now         func() time.Time
}

// New returns an MCP channel.
func New(cfg Config) *Server {
	if cfg.In == nil {
		cfg.In = os.Stdin
	}
	if cfg.Out == nil {
		cfg.Out = os.Stdout
	}
	if cfg.Name == "" {
		cfg.Name = "gowuwu"
	}
	if cfg.Version == "" {
		cfg.Version = "0.4.0"
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = defaultSessionTTL
	}
	return &Server{
		cfg:         cfg,
		sessions:    map[string]*list.Element{},
		order:       list.New(),
		maxSessions: defaultMaxSessions,
		now:         time.Now,
	}
}

// Name is the name of the channel.
func (*Server) Name() string { return "mcp" }

// App is what Handler needs from the application.
type App interface {
	Channel(channel.Key, string) (gowuwu.Channel, error)
}

// Handler builds the app and returns the MCP server over HTTP.
func Handler(app App) (http.Handler, error) {
	ch, err := app.Channel(channel.Key{}, "mcp")
	if err != nil {
		return nil, err
	}
	s, ok := ch.(*Server)
	if !ok {
		return nil, fmt.Errorf("mcp: the app's mcp channel is %T, not *mcp.Server", ch)
	}
	return s.httpHandler(), nil
}

// MountHTTP lets web serve MCP on its own server when Config.Path is set.
func (s *Server) MountHTTP(channel.Key) (string, http.Handler) {
	if s.cfg.Path == "" {
		return "", nil
	}
	return s.cfg.Path, s.httpHandler()
}

type tool struct {
	cmd      *gowuwu.Info
	name     string
	fieldSet *gowuwu.FieldSet
	schema   *gowuwu.Schema
}

// Attach plans every tool. The core calls it once, at the end of Build.
func (s *Server) Attach(_ channel.Key, b *gowuwu.Built) error {
	s.tools = make(map[string]*tool, len(b.Commands))
	infos := make([]toolInfo, 0, len(b.Commands))
	for _, cmd := range b.Commands {
		view, ok := cmd.For("mcp")
		if !ok {
			continue
		}
		var fields []gowuwu.Field
		for _, f := range view.Fields {
			if f.Normal("mcp") {
				fields = append(fields, f)
			}
		}
		t := &tool{cmd: cmd, name: cmd.Address("mcp"), fieldSet: gowuwu.NewFieldSet(fields)}
		if _, dup := s.tools[t.name]; dup {
			return fmt.Errorf("mcp: two commands have the tool name %q", t.name)
		}
		schemas := b.Schemas("#/$defs/")
		t.schema = schemas.Object(fields)
		if defs := schemas.Named(); len(defs) > 0 {
			t.schema.Defs = defs
		}
		s.tools[t.name] = t
		desc := strings.TrimSpace(cmd.Doc.Summary + "\n\n" + cmd.Doc.Description)
		infos = append(infos, toolInfo{Name: t.name, Description: desc, InputSchema: t.schema})
	}
	slices.SortFunc(infos, func(a, b toolInfo) int { return strings.Compare(a.Name, b.Name) })
	encoded, err := channel.MarshalJSON(toolList{Tools: infos}, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("mcp: tools/list: %w", err)
	}
	s.list = encoded
	return nil
}

type (
	request struct {
		Version string         `json:"jsonrpc"`
		ID      jsontext.Value `json:"id"`
		Method  string         `json:"method"`
		Params  jsontext.Value `json:"params"`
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
	serverInfo struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
)

var (
	errParse           = &rpcError{-32700, "invalid JSON"}
	errInvalidRequest  = &rpcError{-32600, "invalid Request"}
	errRequestTooLarge = &rpcError{-32600, "request too large"}
	errUnknownMethod   = &rpcError{-32601, "unknown method"}
	errInvalidParams   = &rpcError{-32602, "invalid params"}
	errNotInitialized  = &rpcError{-32002, "server not initialized"}
)

// decode parses one JSON-RPC request. The error is what to answer with.
func decode(body []byte) (request, *rpcError) {
	var req request
	if err := channel.UnmarshalJSON(body, &req); err != nil {
		if jsontext.Value(body).IsValid() {
			return request{}, errInvalidRequest
		}
		return request{}, errParse
	}
	if !validID(req.ID) {
		req.ID = nil
		return req, errInvalidRequest
	}
	if (req.Version != "" && req.Version != "2.0") || req.Method == "" {
		return req, errInvalidRequest
	}
	return req, nil
}

// validID accepts what JSON-RPC allows: a string, a number or null (or no id at all).
func validID(id jsontext.Value) bool {
	id = bytes.TrimSpace(id)
	if len(id) == 0 {
		return true
	}
	if !id.IsValid() {
		return false
	}
	return id[0] == '"' || id[0] == '-' || id[0] >= '0' && id[0] <= '9' || string(id) == "null"
}

func isNotification(req request) bool { return len(bytes.TrimSpace(req.ID)) == 0 }

// encode answers a request. The id is null when the request had none or was invalid.
func encode(id jsontext.Value, result jsontext.Value, e *rpcError) []byte {
	if len(bytes.TrimSpace(id)) == 0 || !validID(id) {
		id = jsontext.Value("null")
	}
	b, err := channel.MarshalJSON(response{Version: "2.0", ID: id, Result: result, Error: e})
	if err != nil { // only a bad result can fail: say so instead of staying silent
		b, _ = channel.MarshalJSON(response{Version: "2.0", ID: jsontext.Value("null"), Error: &rpcError{-32603, "internal error"}})
	}
	return b
}

func marshalResult(v any) jsontext.Value {
	b, err := channel.MarshalJSON(v, json.Deterministic(true))
	if err != nil {
		return nil
	}
	return b
}

// reply answers a request that decode accepted. It returns nil for a notification.
// initialized is true when the request was a successful initialize.
func (s *Server) reply(ctx context.Context, req request, header func(string) []string, ready bool) (resp []byte, initialized bool) {
	if isNotification(req) {
		return nil, false
	}
	switch req.Method {
	case "initialize":
		return encode(req.ID, marshalResult(map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      serverInfo{s.cfg.Name, s.cfg.Version},
		}), nil), true
	case "ping":
		return encode(req.ID, jsontext.Value("{}"), nil), false
	case "tools/list", "tools/call":
		if s.cfg.RequireInitialize && !ready {
			return encode(req.ID, nil, errNotInitialized), false
		}
		if req.Method == "tools/list" {
			toolsList := s.list
			if toolsList == nil {
				toolsList = jsontext.Value(`{"tools":[]}`)
			}
			return encode(req.ID, toolsList, nil), false
		}
		res, rerr := s.call(ctx, req.Params, header)
		if rerr != nil {
			return encode(req.ID, nil, rerr), false
		}
		return encode(req.ID, marshalResult(res), nil), false
	}
	return encode(req.ID, nil, errUnknownMethod), false
}

func text(s string, isError bool) toolResult {
	return toolResult{IsError: isError, Content: []content{{"text", s}}}
}

func (s *Server) call(ctx context.Context, params jsontext.Value, header func(string) []string) (toolResult, *rpcError) {
	var p struct {
		Name      string         `json:"name"`
		Arguments jsontext.Value `json:"arguments"`
	}
	if len(bytes.TrimSpace(params)) == 0 || channel.UnmarshalJSON(params, &p) != nil || p.Name == "" {
		return toolResult{}, errInvalidParams
	}
	t := s.tools[p.Name]
	if t == nil {
		return toolResult{}, &rpcError{-32602, "unknown tool"}
	}
	var (
		read     func(string) (channel.Raw, bool, error)
		readErr  error
		readOnce bool
	)
	out, err := t.cmd.Run(channel.Key{}, ctx, "mcp", channel.Request{
		Read: func(field string) (channel.Raw, bool, error) {
			if !readOnce {
				readOnce = true
				args := bytes.TrimSpace(p.Arguments)
				if string(args) == "null" {
					args = nil
				}
				read, readErr = gowuwu.ReadJSONSet(channel.Key{}, args, t.fieldSet)
			}
			if readErr != nil {
				return channel.Raw{}, false, readErr
			}
			return read(field)
		},
		Outside: func(kind, name string) ([]string, bool) {
			if kind != "header" || header == nil {
				return nil, false
			}
			v := header(name)
			return v, len(v) > 0
		},
	})
	if err != nil {
		return text(err.Error(), true), nil
	}
	info := t.cmd.Output()
	if info.Result == nil {
		return text("", false), nil
	}
	b, err := channel.MarshalJSON(info.Of(out))
	if err != nil {
		return text(gowuwu.Internal.Message, true), nil
	}
	return text(string(b), false), nil
}

// ---- HTTP

func (s *Server) httpHandler() http.Handler { return http.HandlerFunc(s.serveHTTP) }

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.originAllowed(r.Header.Get("Origin")) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodPost:
		s.post(w, r)
	case http.MethodDelete:
		s.closeSession(w, r)
	default:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// originAllowed protects against DNS rebinding: a browser always sends Origin, other clients
// usually don't.
func (s *Server) originAllowed(origin string) bool {
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return slices.ContainsFunc(s.cfg.AllowedOrigins, func(a string) bool {
		return strings.EqualFold(strings.TrimRight(a, "/"), strings.TrimRight(origin, "/"))
	})
}

func (s *Server) evictExpiredLocked(now time.Time) {
	for elem := s.order.Back(); elem != nil; {
		prev := elem.Prev()
		sess := elem.Value.(*session)
		if now.Sub(sess.lastUsed) < s.cfg.SessionTTL {
			break
		}
		delete(s.sessions, sess.id)
		s.order.Remove(elem)
		elem = prev
	}
}

func (s *Server) hasSession(id string) bool {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	elem, ok := s.sessions[id]
	if !ok {
		return false
	}
	sess := elem.Value.(*session)
	if now.Sub(sess.lastUsed) >= s.cfg.SessionTTL {
		delete(s.sessions, id)
		s.order.Remove(elem)
		s.evictExpiredLocked(now)
		return false
	}
	sess.lastUsed = now
	s.order.MoveToFront(elem)
	return true
}

func (s *Server) post(w http.ResponseWriter, r *http.Request) {
	sid := r.Header.Get(sessionHeader)
	if sid != "" && !s.hasSession(sid) {
		http.Error(w, "unknown session", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		if _, tooBig := errors.AsType[*http.MaxBytesError](err); tooBig {
			http.Error(w, "the body is too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "the body can't be read", http.StatusBadRequest)
		}
		return
	}
	req, rerr := decode(body)
	if rerr != nil {
		writeJSON(w, encode(req.ID, nil, rerr))
		return
	}
	if s.cfg.RequireInitialize && req.Method != "initialize" && sid == "" {
		http.Error(w, "initialize first: "+sessionHeader+" is missing", http.StatusBadRequest)
		return
	}
	resp, initialized := s.reply(r.Context(), req, r.Header.Values, sid != "")
	if initialized {
		id := rand.Text()
		now := s.now()
		s.mu.Lock()
		s.evictExpiredLocked(now)
		for s.order.Len() >= s.maxSessions {
			tail := s.order.Back()
			if tail == nil {
				break
			}
			delete(s.sessions, tail.Value.(*session).id)
			s.order.Remove(tail)
		}
		s.sessions[id] = s.order.PushFront(&session{id: id, lastUsed: now})
		s.mu.Unlock()
		w.Header().Set(sessionHeader, id)
	}
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSON(w, resp)
}

func (s *Server) closeSession(w http.ResponseWriter, r *http.Request) {
	sid := r.Header.Get(sessionHeader)
	if sid == "" {
		http.Error(w, sessionHeader+" is missing", http.StatusBadRequest)
		return
	}
	now := s.now()
	s.mu.Lock()
	elem, ok := s.sessions[sid]
	if ok {
		sess := elem.Value.(*session)
		delete(s.sessions, sid)
		s.order.Remove(elem)
		if now.Sub(sess.lastUsed) >= s.cfg.SessionTTL {
			ok = false
		}
	}
	s.mu.Unlock()
	if !ok {
		http.Error(w, "unknown session", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeJSON(w http.ResponseWriter, b []byte) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

// ---- stdio

type stdioLine struct {
	data     []byte
	tooLarge bool
}

func readLineLimited(r *bufio.Reader, limit int) ([]byte, bool, error) {
	var buf []byte
	var tooLarge bool
	for {
		frag, err := r.ReadSlice('\n')
		linePart := frag
		if err == nil {
			linePart = bytes.TrimSuffix(linePart, []byte{'\n'})
		}
		if !tooLarge {
			if len(buf)+len(linePart) > limit {
				tooLarge = true
				buf = nil
			} else if len(linePart) > 0 {
				buf = append(buf, linePart...)
			}
		}
		if err == nil {
			return buf, tooLarge, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			if errors.Is(err, io.EOF) && (len(buf) > 0 || tooLarge) {
				return buf, tooLarge, nil
			}
			return nil, tooLarge, err
		}
	}
}

// Main answers on stdin for "app mcp".
func (s *Server) Main(_ channel.Key, ctx context.Context, args []string) (bool, error) {
	if !slices.Equal(args, []string{"mcp"}) {
		return false, nil
	}
	// A blocked Read can't be interrupted, so it has its own goroutine and Main stops waiting
	// for it when ctx ends; that goroutine ends only when In returns (closed or EOF).
	lines, end := make(chan stdioLine), make(chan error, 1)
	go func() {
		r := bufio.NewReaderSize(s.cfg.In, 64<<10)
		for {
			line, tooLarge, err := readLineLimited(r, maxBody)
			if err != nil {
				if errors.Is(err, io.EOF) {
					err = nil
				}
				end <- err
				return
			}
			select {
			case lines <- stdioLine{data: line, tooLarge: tooLarge}:
			case <-ctx.Done():
				return
			}
		}
	}()
	ready := false
	for {
		select {
		case item := <-lines:
			if item.tooLarge {
				resp := encode(nil, nil, errRequestTooLarge)
				if _, err := s.cfg.Out.Write(append(resp, '\n')); err != nil {
					return true, err
				}
				continue
			}
			line := item.data
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			var resp []byte
			if req, rerr := decode(line); rerr != nil {
				resp = encode(req.ID, nil, rerr)
			} else {
				var initialized bool
				resp, initialized = s.reply(ctx, req, nil, ready)
				ready = ready || initialized
			}
			if resp == nil {
				continue
			}
			if _, err := s.cfg.Out.Write(append(resp, '\n')); err != nil {
				return true, err
			}
		case err := <-end:
			return true, err
		case <-ctx.Done():
			return true, nil
		}
	}
}

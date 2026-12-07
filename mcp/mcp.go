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
	"mime"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

const (
	protocolVersion    = "2025-03-26"
	sessionHeader      = "Mcp-Session-Id"
	maxBody            = 1 << 20
	maxBatchSize       = 64
	defaultSessionTTL  = 30 * time.Minute
	defaultMaxSessions = 1 << 16
)

// Config configures the MCP channel.
type Config struct {
	In  io.Reader // default: os.Stdin
	Out io.Writer // default: os.Stdout
	// Path mounts MCP on the web server's mux. Empty means "do not mount".
	Path string
	// Name and Version are reported in serverInfo. Defaults: "origo" and "0.4.0".
	Name, Version string
	// AllowedOrigins lists additional permitted HTTP origins.
	AllowedOrigins []string
	// RequireInitialize rejects tools/list, tools/call, resources/*, and prompts/* until initialize has completed.
	RequireInitialize bool
	// SessionTTL sets idle session expiration for HTTP sessions (default: 30m).
	SessionTTL time.Duration
	// Resources lists MCP resources exposed via resources/list and resources/read.
	Resources []Resource
	// Prompts lists MCP prompt templates exposed via prompts/list and prompts/get.
	Prompts []Prompt
}

type session struct {
	id       string
	lastUsed time.Time
}

// Server is the channel. Pass it to core.New.
type Server struct {
	attached      atomic.Bool
	cfg           Config
	tools         map[string]*tool
	list          jsontext.Value
	resources     map[string]Resource
	resourcesList jsontext.Value
	prompts       map[string]Prompt
	promptsList   jsontext.Value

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
		cfg.Name = "origo"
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
	Channel(channel.Key, string) (core.Channel, error)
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
	cmd        *core.Info
	name       string
	fieldSet   *core.FieldSet
	schema     *core.Schema
	structured bool
}

// Attach plans every tool, resource, and prompt. The core calls it once, at the end of Build.
func (s *Server) Attach(_ channel.Key, b *core.Built) error {
	if !s.attached.CompareAndSwap(false, true) {
		return errors.New("mcp: channel already attached")
	}
	s.tools = make(map[string]*tool, len(b.Commands))
	infos := make([]toolInfo, 0, len(b.Commands))
	for _, cmd := range b.Commands {
		view, ok := cmd.For("mcp")
		if !ok {
			continue
		}
		var fields []core.Field
		for _, f := range view.Fields {
			if f.Normal("mcp") {
				fields = append(fields, f)
			}
		}
		t := &tool{cmd: cmd, name: cmd.Address("mcp"), fieldSet: core.NewFieldSet(fields)}
		if _, dup := s.tools[t.name]; dup {
			return fmt.Errorf("mcp: two commands have the tool name %q", t.name)
		}
		schemas := b.Schemas("#/$defs/")
		t.schema = schemas.Object(fields)
		if defs := schemas.Named(); len(defs) > 0 {
			t.schema.Defs = defs
		}
		typ := cmd.Output().Result
		outputSchema := resolveObjectOutputSchema(b, typ)
		t.structured = outputSchema != nil
		if typ != nil && typ.Kind() == reflect.Pointer {
			outputSchema = nil
		}
		s.tools[t.name] = t
		desc := strings.TrimSpace(cmd.Doc.Summary + "\n\n" + cmd.Doc.Description)
		infos = append(infos, toolInfo{
			Name:         t.name,
			Description:  desc,
			InputSchema:  t.schema,
			OutputSchema: outputSchema,
		})
	}
	slices.SortFunc(infos, func(a, b toolInfo) int { return strings.Compare(a.Name, b.Name) })
	encoded, err := channel.MarshalJSON(toolList{Tools: infos}, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("mcp: tools/list: %w", err)
	}
	s.list = encoded
	return s.attachResourcesAndPrompts()
}

func resolveObjectOutputSchema(b *core.Built, t reflect.Type) *core.Schema {
	if t == nil {
		return nil
	}
	schemas := b.Schemas("#/$defs/")
	out := schemas.Type(t)
	if out == nil {
		return nil
	}
	defs := schemas.Named()
	// core.Schemas.Type emits $ref for named structs; promote top-level object definitions
	// because MCP outputSchema requires a root "type": "object" schema.
	if out.Type == "" && strings.HasPrefix(out.Ref, "#/$defs/") {
		name := strings.TrimPrefix(out.Ref, "#/$defs/")
		if def := defs[name]; def != nil && def.Type == "object" {
			out = def
			ref := "#/$defs/" + name
			if !schemaUsesRef(def, ref, map[*core.Schema]bool{}) && !defsUseRef(defs, name, ref, map[*core.Schema]bool{}) {
				delete(defs, name)
			}
		}
	}
	if out.Type != "object" {
		return nil
	}
	if len(defs) > 0 {
		cp := *out
		cp.Defs = defs
		out = &cp
	}
	return out
}

func schemaUsesRef(s *core.Schema, ref string, seen map[*core.Schema]bool) bool {
	if s == nil || seen[s] {
		return false
	}
	seen[s] = true
	if s.Ref == ref {
		return true
	}
	if schemaUsesRef(s.Items, ref, seen) || schemaUsesRef(s.AdditionalProperties, ref, seen) {
		return true
	}
	for _, prop := range s.Properties {
		if schemaUsesRef(prop, ref, seen) {
			return true
		}
	}
	for _, sub := range s.OneOf {
		if schemaUsesRef(sub, ref, seen) {
			return true
		}
	}
	for _, def := range s.Defs {
		if schemaUsesRef(def, ref, seen) {
			return true
		}
	}
	return false
}

func defsUseRef(defs map[string]*core.Schema, skip, ref string, seen map[*core.Schema]bool) bool {
	for k, v := range defs {
		if k != skip && schemaUsesRef(v, ref, seen) {
			return true
		}
	}
	return false
}

type messageKind int

const (
	msgInvalid messageKind = iota
	msgRequest
	msgNotification
	msgResponse
)

type (
	request struct {
		Version string         `json:"jsonrpc"`
		ID      jsontext.Value `json:"id"`
		Method  string         `json:"method"`
		Params  jsontext.Value `json:"params"`
		Result  jsontext.Value `json:"result"`
		Error   jsontext.Value `json:"error"`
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
		Name         string       `json:"name"`
		Description  string       `json:"description,omitzero"`
		InputSchema  *core.Schema `json:"inputSchema"`
		OutputSchema *core.Schema `json:"outputSchema,omitzero"`
	}
	toolResult struct {
		IsError           bool           `json:"isError"`
		Content           []content      `json:"content"`
		StructuredContent jsontext.Value `json:"structuredContent,omitzero"`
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

func decodeMessage(body []byte) (request, messageKind, *rpcError) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !jsontext.Value(trimmed).IsValid() {
		return request{}, msgInvalid, errParse
	}
	if trimmed[0] != '{' {
		return request{}, msgInvalid, errInvalidRequest
	}
	var req request
	if err := channel.UnmarshalJSON(trimmed, &req); err != nil {
		return request{}, msgInvalid, errInvalidRequest
	}
	nullErrorID := req.Method == "" && bytes.Equal(req.ID, []byte("null")) && len(req.Error) != 0
	if !validID(req.ID) && !nullErrorID {
		req.ID = nil
		return req, msgInvalid, errInvalidRequest
	}
	if req.Version != "2.0" {
		return req, msgInvalid, errInvalidRequest
	}
	if req.Method == "" {
		hasID := len(bytes.TrimSpace(req.ID)) > 0
		hasResult := len(bytes.TrimSpace(req.Result)) > 0
		hasError := len(bytes.TrimSpace(req.Error)) > 0
		if hasID && hasResult != hasError {
			return req, msgResponse, nil
		}
		return req, msgInvalid, errInvalidRequest
	}
	if isNotification(req) {
		return req, msgNotification, nil
	}
	return req, msgRequest, nil
}

func validID(id jsontext.Value) bool {
	id = bytes.TrimSpace(id)
	if len(id) == 0 {
		return true
	}
	if !id.IsValid() {
		return false
	}
	return id[0] == '"' || (id[0] == '-' || id[0] >= '0' && id[0] <= '9') && !bytes.ContainsAny(id, ".eE")
}

func isNotification(req request) bool { return len(bytes.TrimSpace(req.ID)) == 0 }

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

func (s *Server) reply(ctx context.Context, req request, header func(string) []string, ready bool) (resp []byte, initialized bool) {
	if isNotification(req) {
		return nil, false
	}
	switch req.Method {
	case "initialize":
		caps := map[string]any{"tools": map[string]any{}}
		if len(s.resources) > 0 {
			caps["resources"] = map[string]any{}
		}
		if len(s.prompts) > 0 {
			caps["prompts"] = map[string]any{}
		}
		return encode(req.ID, marshalResult(map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    caps,
			"serverInfo":      serverInfo{s.cfg.Name, s.cfg.Version},
		}), nil), true
	case "ping":
		return encode(req.ID, jsontext.Value("{}"), nil), false
	case "tools/list", "tools/call", "resources/list", "resources/read", "prompts/list", "prompts/get":
		if s.cfg.RequireInitialize && !ready {
			return encode(req.ID, nil, errNotInitialized), false
		}
		switch req.Method {
		case "tools/list":
			toolsList := s.list
			if toolsList == nil {
				toolsList = jsontext.Value(`{"tools":[]}`)
			}
			return encode(req.ID, toolsList, nil), false
		case "tools/call":
			res, rerr := s.call(ctx, req.Params, header)
			if rerr != nil {
				return encode(req.ID, nil, rerr), false
			}
			return encode(req.ID, marshalResult(res), nil), false
		case "resources/list":
			resList := s.resourcesList
			if resList == nil {
				resList = jsontext.Value(`{"resources":[]}`)
			}
			return encode(req.ID, resList, nil), false
		case "resources/read":
			res, rerr := s.readResource(ctx, req.Params)
			if rerr != nil {
				return encode(req.ID, nil, rerr), false
			}
			return encode(req.ID, res, nil), false
		case "prompts/list":
			prList := s.promptsList
			if prList == nil {
				prList = jsontext.Value(`{"prompts":[]}`)
			}
			return encode(req.ID, prList, nil), false
		case "prompts/get":
			res, rerr := s.getPrompt(ctx, req.Params)
			if rerr != nil {
				return encode(req.ID, nil, rerr), false
			}
			return encode(req.ID, res, nil), false
		}
	}
	return encode(req.ID, nil, errUnknownMethod), false
}

func (s *Server) handleBatch(ctx context.Context, trimmed []byte, header func(string) []string, ready bool) []byte {
	dec := jsontext.NewDecoder(bytes.NewReader(trimmed))
	if _, err := dec.ReadToken(); err != nil {
		return encode(nil, nil, errParse)
	}
	// Validate the entire bounded batch before invoking any callback.
	var items []jsontext.Value
	for dec.PeekKind() != ']' {
		raw, err := dec.ReadValue()
		if err != nil {
			return encode(nil, nil, errParse)
		}
		if len(items) == maxBatchSize {
			return encode(nil, nil, errInvalidRequest)
		}
		items = append(items, raw.Clone())
	}
	if _, err := dec.ReadToken(); err != nil {
		return encode(nil, nil, errParse)
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return encode(nil, nil, errParse)
	}
	if len(items) == 0 {
		return encode(nil, nil, errInvalidRequest)
	}
	resps := make([][]byte, 0, len(items))
	for _, raw := range items {
		req, kind, rerr := decodeMessage(raw)
		switch {
		case rerr != nil:
			resps = append(resps, encode(req.ID, nil, rerr))
		case kind == msgRequest && req.Method == "initialize":
			resps = append(resps, encode(req.ID, nil, errInvalidRequest))
		case kind == msgRequest:
			itemResp, _ := s.reply(ctx, req, header, ready)
			resps = append(resps, itemResp)
		}
	}
	if len(resps) == 0 {
		return nil
	}
	return encodeBatch(resps)
}

func encodeBatch(resps [][]byte) []byte {
	size := 2 + len(resps) - 1
	for _, r := range resps {
		size += len(r)
	}
	buf := make([]byte, 0, size)
	buf = append(buf, '[')
	for i, r := range resps {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, r...)
	}
	buf = append(buf, ']')
	return buf
}

func (s *Server) handleLine(ctx context.Context, line []byte, ready bool) (resp []byte, initialized bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		return s.handleBatch(ctx, trimmed, nil, ready), false
	}
	req, kind, rerr := decodeMessage(trimmed)
	if rerr != nil {
		return encode(req.ID, nil, rerr), false
	}
	if kind != msgRequest {
		return nil, false
	}
	return s.reply(ctx, req, nil, ready)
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
	args := bytes.TrimSpace(p.Arguments)
	if bytes.Equal(args, []byte("null")) {
		args = nil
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
				read, readErr = core.ReadJSONSet(channel.Key{}, args, t.fieldSet)
			}
			if readErr != nil {
				return channel.Raw{}, false, readErr
			}
			return read(field)
		},
		CheckEmpty: func() error {
			if readOnce {
				return readErr
			}
			_, err := core.ReadJSONSet(channel.Key{}, args, nil)
			return err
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
		return text(core.Internal.Message, true), nil
	}
	res := text(string(b), false)
	if t.structured && bytes.HasPrefix(bytes.TrimSpace(b), []byte("{")) {
		res.StructuredContent = jsontext.Value(b)
	}
	return res, nil
}

func (s *Server) httpHandler() http.Handler { return http.HandlerFunc(s.serveHTTP) }

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.originAllowed(r) {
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
func (s *Server) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) || loopbackHost(u.Hostname()) && loopbackHost((&url.URL{Host: r.Host}).Hostname()) {
		return true
	}
	return slices.ContainsFunc(s.cfg.AllowedOrigins, func(a string) bool {
		return strings.EqualFold(strings.TrimRight(a, "/"), strings.TrimRight(origin, "/"))
	})
}

func loopbackHost(host string) bool {
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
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
	s.mu.Lock()
	now := s.now()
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

func (s *Server) issueSession(w http.ResponseWriter) {
	id := rand.Text()
	s.mu.Lock()
	now := s.now()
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

func (s *Server) post(w http.ResponseWriter, r *http.Request) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	_, subtype, _ := strings.Cut(mediaType, "/")
	if err != nil || mediaType != "application/json" && (len(subtype) <= len("+json") || !strings.HasSuffix(subtype, "+json")) {
		http.Error(w, "a JSON Content-Type is required", http.StatusUnsupportedMediaType)
		return
	}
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
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		resp := s.handleBatch(r.Context(), trimmed, r.Header.Values, sid != "")
		if resp == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSON(w, resp)
		return
	}
	req, kind, rerr := decodeMessage(trimmed)
	if rerr != nil {
		writeJSON(w, encode(req.ID, nil, rerr))
		return
	}
	if kind != msgRequest {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	resp, initialized := s.reply(r.Context(), req, r.Header.Values, sid != "")
	if initialized {
		s.issueSession(w)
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
	s.mu.Lock()
	now := s.now()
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
			resp, initialized := s.handleLine(ctx, line, ready)
			ready = ready || initialized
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

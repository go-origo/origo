package mcp

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"slices"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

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
		Code    int              `json:"code"`
		Message string           `json:"message"`
		Data    *unsupportedData `json:"data,omitzero"`
	}
	toolList struct {
		Tools []toolInfo `json:"tools"`
	}
	toolInfo struct {
		Name         string           `json:"name"`
		Description  string           `json:"description,omitzero"`
		InputSchema  *core.Schema     `json:"inputSchema"`
		OutputSchema *core.Schema     `json:"outputSchema,omitzero"`
		Annotations  *ToolAnnotations `json:"annotations,omitzero"`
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
	errParse           = &rpcError{Code: -32700, Message: "invalid JSON"}
	errInvalidRequest  = &rpcError{Code: -32600, Message: "invalid Request"}
	errRequestTooLarge = &rpcError{Code: -32600, Message: "request too large"}
	errUnknownMethod   = &rpcError{Code: -32601, Message: "unknown method"}
	errInvalidParams   = &rpcError{Code: -32602, Message: "invalid params"}
	errNotInitialized  = &rpcError{Code: -32002, Message: "server not initialized"}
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

func responseID(id jsontext.Value) jsontext.Value {
	if len(bytes.TrimSpace(id)) == 0 || !validID(id) {
		return jsontext.Value("null")
	}
	return id
}

// cachedList holds JSON produced by channel.MarshalJSON, such as the lists of build time.
// Only the request ID needs encoding when serving it.
type cachedList []byte

func (list cachedList) reply(id jsontext.Value) []byte {
	id = responseID(id)
	const prefix = `{"jsonrpc":"2.0","id":`
	const result = `,"result":`
	b := make([]byte, 0, len(prefix)+len(id)+len(result)+len(list)+1)
	b = append(b, prefix...)
	b, err := jsontext.AppendFormat(b, id, channel.JSONOptions())
	if err != nil {
		return encode(nil, nil, &rpcError{Code: -32603, Message: "internal error"})
	}
	b = append(b, result...)
	b = append(b, list...)
	return append(b, '}')
}

func encode(id jsontext.Value, result jsontext.Value, e *rpcError) []byte {
	b, err := channel.MarshalJSON(response{Version: "2.0", ID: responseID(id), Result: result, Error: e})
	if err != nil { // only a bad result can fail: say so instead of staying silent
		b, _ = channel.MarshalJSON(response{Version: "2.0", ID: jsontext.Value("null"), Error: &rpcError{Code: -32603, Message: "internal error"}})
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

// reply answers a request of sessionVersions.
func (s *Server) reply(ctx context.Context, req request, header func(string) []string, ready bool) (resp []byte, initialized bool) {
	switch req.Method {
	case "initialize":
		return encode(req.ID, marshalResult(map[string]any{
			"protocolVersion": sessionVersion(req.Params),
			"capabilities":    s.capabilities(),
			"serverInfo":      serverInfo{s.cfg.Name, s.cfg.Version},
		}), nil), true
	case "ping":
		return encode(req.ID, jsontext.Value("{}"), nil), false
	case "tools/list", "tools/call", "resources/list", "resources/read", "prompts/list", "prompts/get":
		if s.cfg.RequireInitialize && !ready {
			return encode(req.ID, nil, errNotInitialized), false
		}
	}
	result, rerr := s.answer(ctx, req, header)
	if rerr != nil {
		return encode(req.ID, nil, rerr), false
	}
	return cachedList(result).reply(req.ID), false
}

// answer runs the methods that every version has. A result is a JSON object.
func (s *Server) answer(ctx context.Context, req request, header func(string) []string) (jsontext.Value, *rpcError) {
	switch req.Method {
	case "tools/list":
		return listOr(s.list, `{"tools":[]}`), nil
	case "tools/call":
		res, rerr := s.call(ctx, req.Params, header)
		if rerr != nil {
			return nil, rerr
		}
		result := marshalResult(res)
		if result == nil {
			return nil, &rpcError{Code: codeInternal, Message: "internal error"}
		}
		return result, nil
	case "resources/list":
		return listOr(s.resourcesList, `{"resources":[]}`), nil
	case "resources/read":
		return s.readResource(ctx, req.Params)
	case "prompts/list":
		return listOr(s.promptsList, `{"prompts":[]}`), nil
	case "prompts/get":
		return s.getPrompt(ctx, req.Params)
	}
	return nil, errUnknownMethod
}

func listOr(list cachedList, empty string) jsontext.Value {
	if list == nil {
		return jsontext.Value(empty)
	}
	return jsontext.Value(list)
}

// sessionVersion is the version that initialize agrees on: the one the client asks for when
// it is supported, the newest one otherwise.
func sessionVersion(params jsontext.Value) string {
	var p struct {
		Version string `json:"protocolVersion"`
	}
	if channel.UnmarshalJSON(params, &p) == nil && slices.Contains(sessionVersions, p.Version) {
		return p.Version
	}
	return sessionVersions[0]
}

func (s *Server) capabilities() map[string]any {
	caps := map[string]any{"tools": map[string]any{}}
	if len(s.resources) > 0 {
		caps["resources"] = map[string]any{}
	}
	if len(s.prompts) > 0 {
		caps["prompts"] = map[string]any{}
	}
	return caps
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
		case kind == msgRequest && req.stateless(): // it has no batches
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

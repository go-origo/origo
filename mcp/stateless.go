package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/go-origo/origo/internal/channel"
)

// protocolVersion is the current version of MCP, where every request states its version and
// stands on its own: there is no initialize and no session.
const protocolVersion = "2026-07-28"

// sessionVersions are the older versions, newest first, where a client starts with initialize.
var sessionVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26"}

var supportedVersions = append([]string{protocolVersion}, sessionVersions...)

const (
	versionHeader = "Mcp-Protocol-Version" // as net/http spells it: Get allocates to change the case
	methodHeader  = "Mcp-Method"
	nameHeader    = "Mcp-Name"

	metaVersion      = "io.modelcontextprotocol/protocolVersion"
	metaCapabilities = "io.modelcontextprotocol/clientCapabilities"
	metaServerInfo   = "io.modelcontextprotocol/serverInfo"

	codeMethodNotFound     = -32601
	codeInvalidParams      = -32602
	codeInternal           = -32603
	codeResourceNotFound   = -32002 // before 2026-07-28
	codeHeaderMismatch     = -32020
	codeUnsupportedVersion = -32022
)

// unsupportedData tells a client which versions it can use instead.
type unsupportedData struct {
	Supported []string `json:"supported"`
	Requested string   `json:"requested"`
}

// requestMeta reads the version of a request and whether it declares the capabilities of the
// client. The version is "" when params has none or it isn't a string.
func requestMeta(params jsontext.Value) (version string, capabilities bool) {
	// The common case of the older versions. The key can also be written with \u escapes.
	if !bytes.Contains(params, []byte(`"_meta"`)) && !bytes.Contains(params, []byte(`\u`)) {
		return "", false
	}
	return readMeta(params)
}

func readMeta(params jsontext.Value) (version string, capabilities bool) {
	var p struct {
		Meta map[string]jsontext.Value `json:"_meta"`
	}
	if channel.UnmarshalJSON(params, &p) != nil {
		return "", false
	}
	if channel.UnmarshalJSON(p.Meta[metaVersion], &version) != nil {
		version = ""
	}
	return version, p.Meta[metaCapabilities].Kind() == '{'
}

// isStateless reports whether a request follows the rules of protocolVersion, or of a version
// newer than those known here, rather than those of sessionVersions.
func isStateless(method, version string) bool {
	if version == "" {
		return method == "server/discover"
	}
	return !slices.Contains(sessionVersions, version)
}

func (r request) stateless() bool {
	version, _ := requestMeta(r.Params)
	return isStateless(r.Method, version)
}

func errUnsupportedVersion(version string) *rpcError {
	return &rpcError{
		Code:    codeUnsupportedVersion,
		Message: "unsupported protocol version",
		Data:    &unsupportedData{Supported: supportedVersions, Requested: version},
	}
}

// replyStateless answers a request of protocolVersion.
func (s *Server) replyStateless(ctx context.Context, req request, header func(string) []string) ([]byte, *rpcError) {
	result, rerr := s.statelessResult(ctx, req, header)
	if rerr != nil {
		return encode(req.ID, nil, rerr), rerr
	}
	return cachedList(result).reply(req.ID), nil
}

func (s *Server) statelessResult(ctx context.Context, req request, header func(string) []string) (jsontext.Value, *rpcError) {
	version, capabilities := requestMeta(req.Params)
	switch {
	case version == "":
		return nil, &rpcError{Code: codeInvalidParams, Message: "params._meta needs " + metaVersion}
	case version != protocolVersion:
		return nil, errUnsupportedVersion(version)
	case !capabilities:
		return nil, &rpcError{Code: codeInvalidParams, Message: "params._meta needs " + metaCapabilities}
	}
	var result jsontext.Value
	var rerr *rpcError
	if req.Method == "server/discover" {
		result = marshalResult(map[string]any{
			"supportedVersions": supportedVersions,
			"capabilities":      s.capabilities(),
		})
	} else {
		result, rerr = s.answer(ctx, req, header)
	}
	if rerr != nil {
		if rerr.Code == codeResourceNotFound {
			rerr = &rpcError{Code: codeInvalidParams, Message: rerr.Message}
		}
		return nil, rerr
	}
	// Every result is a JSON object with at least one member: add the ones of this version.
	prefix := s.resultPrefix
	if req.Method != "tools/call" && req.Method != "prompts/get" {
		prefix = s.cacheablePrefix
	}
	return slices.Concat(prefix, result[1:]), nil
}

// buildPrefixes encodes the members that protocolVersion adds to a result. Results that a
// client may keep say not to: a deploy can change the lists, and a resource can change or
// depend on the caller.
func (s *Server) buildPrefixes() error {
	info, err := channel.MarshalJSON(serverInfo{s.cfg.Name, s.cfg.Version})
	if err != nil {
		return fmt.Errorf("mcp: Name or Version: %w", err)
	}
	s.resultPrefix = fmt.Appendf(nil, `{"resultType":"complete","_meta":{%q:%s},`, metaServerInfo, info)
	s.cacheablePrefix = append(bytes.Clone(s.resultPrefix), `"ttlMs":0,"cacheScope":"private",`...)
	return nil
}

// checkVersion refuses a version that origo does not speak, for any kind of message, and more
// than one: a proxy may read another one than origo.
func checkVersion(h http.Header) *rpcError {
	values := h.Values(versionHeader)
	if len(values) > 1 {
		return errHeaderMismatch(versionHeader)
	}
	if len(values) == 1 && values[0] != "" && !slices.Contains(supportedVersions, values[0]) {
		return errUnsupportedVersion(values[0])
	}
	return nil
}

// checkHeaders compares the headers of a request with its body. Proxies route on the headers
// and origo runs the body, so the two must agree.
func checkHeaders(h http.Header, req request) *rpcError {
	version, _ := requestMeta(req.Params)
	if version != "" && !hasHeader(h, versionHeader, version) {
		return errHeaderMismatch(versionHeader)
	}
	if !isStateless(req.Method, version) {
		return nil
	}
	if !hasHeader(h, methodHeader, req.Method) {
		return errHeaderMismatch(methodHeader)
	}
	var p struct {
		Name jsontext.Value `json:"name"`
		URI  jsontext.Value `json:"uri"`
	}
	var raw jsontext.Value
	switch req.Method {
	case "tools/call", "prompts/get":
		_ = channel.UnmarshalJSON(req.Params, &p)
		raw = p.Name
	case "resources/read":
		_ = channel.UnmarshalJSON(req.Params, &p)
		raw = p.URI
	case "tools/list", "prompts/list", "resources/list", "server/discover": // no name
	default:
		return nil // an unknown method, whose error says so
	}
	var name string
	_ = channel.UnmarshalJSON(raw, &name)
	values := h.Values(nameHeader)
	if name == "" && len(values) == 0 {
		return nil // the method refuses params without the name it needs
	}
	if len(values) != 1 || !headerIs(values[0], name) {
		return errHeaderMismatch(nameHeader)
	}
	return nil
}

func errHeaderMismatch(name string) *rpcError {
	return &rpcError{Code: codeHeaderMismatch, Message: "the header " + name + " is missing or does not match the body"}
}

func hasHeader(h http.Header, name, want string) bool {
	values := h.Values(name)
	return len(values) == 1 && values[0] == want
}

// headerIs reports whether a header value, printable ASCII or "=?base64?...?=", stands for want.
func headerIs(value, want string) bool {
	if encoded, ok := strings.CutPrefix(value, "=?base64?"); ok {
		if encoded, ok = strings.CutSuffix(encoded, "?="); ok {
			b, err := base64.StdEncoding.Strict().DecodeString(encoded)
			return err == nil && string(b) == want
		}
	}
	return value == want && !strings.ContainsFunc(value, func(r rune) bool { return r < ' ' || r > '~' })
}

// errorStatus is the HTTP status of an error of protocolVersion.
func errorStatus(e *rpcError) int {
	switch {
	case e == nil, e.Code == codeInternal:
		return http.StatusOK
	case e.Code == codeMethodNotFound:
		return http.StatusNotFound
	}
	return http.StatusBadRequest
}

// writeError writes an error of protocolVersion. It has no ID when that of the message can't
// be read, where the older versions use a null one.
func writeError(w http.ResponseWriter, id jsontext.Value, e *rpcError) {
	if len(id) > 0 && validID(id) {
		writeJSON(w, errorStatus(e), encode(id, nil, e))
		return
	}
	b, _ := channel.MarshalJSON(struct {
		Version string    `json:"jsonrpc"`
		Error   *rpcError `json:"error"`
	}{"2.0", e})
	writeJSON(w, errorStatus(e), b)
}

// Package mcp is the Model Context Protocol channel: every command with an MCP address is a
// tool. It speaks JSON-RPC 2.0 on stdin/stdout ("app mcp") and over HTTP (Streamable HTTP,
// POST only), either through Handler or mounted on the web server with Config.Path.
//
// It speaks MCP 2026-07-28, where every request stands on its own, and the versions from
// 2025-03-26 to 2025-11-25, where a client starts with initialize. The version of a request
// decides; an app does nothing. resources/subscribe, subscriptions/listen and requests to the
// client are not supported, and capabilities say so.
//
// Both transports reject unknown methods and invalid requests with JSON-RPC errors. HTTP also
// checks Host and Origin, that the headers of a 2026-07-28 request match its body, and keeps
// Mcp-Session-Id sessions for the older versions.
//
// A stream command is a tool whose result collects every item as {"items":[...]}. More than
// Config.MaxStreamItems items fail the call instead of truncating the list.
package mcp

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

const (
	sessionHeader      = "Mcp-Session-Id"
	maxBody            = 1 << 20
	maxBatchSize       = 64
	defaultSessionTTL  = 30 * time.Minute
	defaultMaxSessions = 1 << 16
	defaultMaxPerIP    = 1 << 10
	defaultStreamItems = 1000
)

// Config configures the MCP channel.
type Config struct {
	In  io.Reader // default: os.Stdin
	Out io.Writer // default: os.Stdout
	// Path mounts MCP on the web server's mux. It follows the rule shared by web, ws, and mcp:
	// "" selects the default and "-" mounts no route. MCP over HTTP is opt-in, so the default
	// is no route and "" and "-" both leave MCP unmounted.
	Path string
	// Name and Version are reported in serverInfo. Name defaults to "origo". Version defaults
	// to the main module version from debug.ReadBuildInfo, or "0.0.0" when that is unavailable,
	// empty, or "(devel)".
	Name, Version string
	// AllowedHosts lists exact HTTP Host values beyond loopback, including port when present.
	AllowedHosts []string
	// AllowedOrigins lists the HTTP origins permitted besides the request's own
	// host and port.
	AllowedOrigins []string
	// RequireInitialize rejects tools/list, tools/call, resources/*, and prompts/* until initialize
	// has completed. It is for the versions before 2026-07-28, which has no initialize.
	RequireInitialize bool
	// SessionTTL sets idle session expiration for HTTP sessions (default: 30m).
	// It cannot be disabled; a negative value makes Build fail.
	SessionTTL time.Duration
	// MaxSessions caps the live HTTP sessions (default: 65536). At the cap,
	// initialize fails with 503 and Retry-After: a live session is never dropped
	// to make room for a new one. A negative value makes Build fail.
	MaxSessions int
	// MaxSessionsPerClient caps the live sessions of one client address (default:
	// 1024), so that one client can't take all of MaxSessions; past it, initialize
	// fails with 429. The address is the IP of Request.RemoteAddr, the /64 network
	// for IPv6. Behind a reverse proxy every client has the proxy's address: restore
	// the real one with web/middleware.RealIP, or raise this to MaxSessions. A
	// negative value makes Build fail.
	MaxSessionsPerClient int
	// Resources lists MCP resources exposed via resources/list and resources/read.
	Resources []Resource
	// Prompts lists MCP prompt templates exposed via prompts/list and prompts/get.
	Prompts []Prompt
	// MaxStreamItems caps the items a stream command collects into its tool result
	// {"items": [...]} (default: 1000). A stream that sends more is stopped and the
	// call fails instead of returning a truncated list. A negative value makes Build fail.
	MaxStreamItems int
}

type session struct {
	id       string
	client   string // see clientKey
	lastUsed time.Time
}

// Server is the MCP channel. List it in origo.Config.Channels.
type Server struct {
	given         Config // what New received
	attached      atomic.Bool
	cfg           Config
	tools         map[string]*tool
	list          cachedList
	resources     map[string]Resource
	resourcesList cachedList
	prompts       map[string]Prompt
	promptsList   cachedList
	// What protocolVersion adds at the start of a result; see buildPrefixes.
	resultPrefix, cacheablePrefix []byte

	mu        sync.Mutex
	sessions  map[string]*list.Element
	order     *list.List     // front = most recently used, back = least recently used
	perClient map[string]int // live sessions of each client
	now       func() time.Time
	built     *core.Built
}

// New returns an MCP channel.
func New(cfg Config) *Server {
	given := cfg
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
		cfg.Version = buildVersion(debug.ReadBuildInfo())
	}
	if cfg.SessionTTL == 0 {
		cfg.SessionTTL = defaultSessionTTL
	}
	if cfg.MaxStreamItems == 0 {
		cfg.MaxStreamItems = defaultStreamItems
	}
	if cfg.MaxSessions == 0 {
		cfg.MaxSessions = defaultMaxSessions
	}
	if cfg.MaxSessionsPerClient == 0 {
		cfg.MaxSessionsPerClient = defaultMaxPerIP
	}
	cfg.AllowedHosts = slices.Clone(cfg.AllowedHosts)
	cfg.AllowedOrigins = slices.Clone(cfg.AllowedOrigins)
	return &Server{
		given:     given,
		cfg:       cfg,
		sessions:  map[string]*list.Element{},
		order:     list.New(),
		perClient: map[string]int{},
		now:       time.Now,
	}
}

// Config returns the configuration New received, before its defaults. origo.New reads it to
// apply the environment and Options.Configure to a copy.
func (s *Server) Config(channel.Key) Config { return s.given }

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

func buildVersion(info *debug.BuildInfo, ok bool) string {
	if !ok || info == nil || info.Main.Version == "" || info.Main.Version == "(devel)" {
		return "0.0.0"
	}
	return info.Main.Version
}

// MountHTTP lets web serve MCP on its own server when Config.Path is set.
func (s *Server) MountHTTP(channel.Key) (string, http.Handler) {
	if s.cfg.Path == "" || s.cfg.Path == "-" {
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
	if s.now == nil {
		return errors.New("mcp: use mcp.New to construct a server")
	}
	if s.cfg.SessionTTL < 0 {
		return errors.New("mcp: SessionTTL must be nonnegative")
	}
	if s.cfg.MaxSessions < 0 || s.cfg.MaxSessionsPerClient < 0 {
		return errors.New("mcp: MaxSessions and MaxSessionsPerClient must be nonnegative")
	}
	if s.cfg.MaxStreamItems < 0 {
		return errors.New("mcp: MaxStreamItems must be nonnegative")
	}
	if !s.attached.CompareAndSwap(false, true) {
		return errors.New("mcp: channel already attached")
	}
	s.built = b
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
		var outputSchema *core.Schema
		if cmd.Stream {
			outputSchema = streamOutputSchema(b, typ)
			t.structured = true
		} else {
			outputSchema = resolveObjectOutputSchema(b, typ)
			t.structured = outputSchema != nil
			if typ != nil && typ.Kind() == reflect.Pointer {
				outputSchema = nil
			}
		}
		annotations, err := readAnnotations(cmd)
		if err != nil {
			return fmt.Errorf("%s: %w", cmd.At, err)
		}
		s.tools[t.name] = t
		desc := strings.TrimSpace(cmd.Doc.Summary + "\n\n" + cmd.Doc.Description)
		infos = append(infos, toolInfo{
			Name:         t.name,
			Description:  desc,
			InputSchema:  t.schema,
			OutputSchema: outputSchema,
			Annotations:  annotations,
		})
	}
	slices.SortFunc(infos, func(a, b toolInfo) int { return strings.Compare(a.Name, b.Name) })
	encoded, err := channel.MarshalJSON(toolList{Tools: infos}, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("mcp: tools/list: %w", err)
	}
	s.list = encoded
	if err := s.buildPrefixes(); err != nil {
		return err
	}
	return s.attachResourcesAndPrompts()
}

// streamOutputSchema describes the {"items": [...]} result a stream tool returns.
func streamOutputSchema(b *core.Built, item reflect.Type) *core.Schema {
	schemas := b.Schemas("#/$defs/")
	items := &core.Schema{Type: "array", Items: schemas.Type(item)}
	out := &core.Schema{Type: "object", Properties: map[string]*core.Schema{"items": items}, Required: []string{"items"}}
	if defs := schemas.Named(); len(defs) > 0 {
		out.Defs = defs
	}
	return out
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
		return toolResult{}, &rpcError{Code: -32602, Message: "unknown tool"}
	}
	read, checkEmpty := core.JSONRequest(channel.Key{}, p.Arguments, t.fieldSet)
	req := channel.Request{
		Read:       read,
		CheckEmpty: checkEmpty,
		Outside: func(kind, name string) ([]string, bool) {
			if kind != "header" || header == nil {
				return nil, false
			}
			v := header(name)
			return v, len(v) > 0
		},
	}
	if t.cmd.Stream {
		return s.callStream(ctx, t, req), nil
	}
	out, err := t.cmd.Run(channel.Key{}, ctx, "mcp", req)
	if err != nil {
		return text(err.Error(), true), nil
	}
	info := t.cmd.Output()
	if info.Result == nil {
		return text("", false), nil
	}
	b, err := channel.MarshalJSON(info.Of(out))
	if err != nil {
		t.cmd.ReportFailure(channel.Key{}, ctx, "mcp", "the output can't be JSON", err)
		return text(core.Internal.Message, true), nil
	}
	res := text(string(b), false)
	if t.structured && bytes.HasPrefix(bytes.TrimSpace(b), []byte("{")) {
		res.StructuredContent = jsontext.Value(b)
	}
	return res, nil
}

var errTooManyItems = errors.New("mcp: too many stream items")

// callStream collects the items of a stream command into {"items": [...]}. Going past
// MaxStreamItems stops the command and fails the call rather than truncating the list.
func (s *Server) callStream(ctx context.Context, t *tool, req channel.Request) toolResult {
	var items bytes.Buffer
	items.WriteString(`{"items":[`)
	noDuration := t.cmd.Output().NoDuration
	count := 0
	var sendErr error
	err := t.cmd.RunStream(channel.Key{}, ctx, "mcp", req, func(item any) error {
		if count >= s.cfg.MaxStreamItems {
			sendErr = errTooManyItems
			return sendErr
		}
		if count > 0 {
			items.WriteByte(',')
		}
		if err := channel.WriteResultJSON(&items, item, noDuration); err != nil {
			t.cmd.ReportFailure(channel.Key{}, ctx, "mcp", "a stream item can't be JSON", err)
			sendErr = err
			return err
		}
		count++
		return nil
	})
	switch {
	case err != nil:
		return text(err.Error(), true)
	case errors.Is(sendErr, errTooManyItems):
		return text(fmt.Sprintf("the stream sent more than %d items (MaxStreamItems)", s.cfg.MaxStreamItems), true)
	case sendErr != nil:
		return text(core.Internal.Message, true)
	}
	items.WriteString("]}")
	res := text(items.String(), false)
	res.StructuredContent = items.Bytes()
	return res
}

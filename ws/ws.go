// Package ws is the WebSocket channel: every command with a WS address is a method callable
// over one RFC 6455 connection. It mounts on the web server (Config.Path, default "/ws") or
// serves through Handler.
//
// Each text or binary message is a call, and calls on one connection run concurrently.
// Replies use the frame type of the request:
//
//	→ {"id": 1, "method": "todo.create", "input": {"title": "Milk"}}
//	← {"id": 1, "output": {"id": 7, "title": "Milk"}}
//	← {"id": 2, "error": {"category": "invalid", "code": "invalid_input", "message": "...", "errors": [...]}}
//
// A stream command sends any number of items, then its final reply:
//
//	→ {"id": 3, "method": "todo.watch", "input": {"list_id": 1}}
//	← {"id": 3, "item": {"id": 7, "title": "Milk"}}
//	← {"id": 3, "item": {"id": 8, "title": "Eggs"}}
//	← {"id": 3, "output": null}
//
// A failure after some items ends the stream with {"id": 3, "error": {...}} instead. A stream
// holds one MaxInFlight slot until it ends.
//
// The reserved method "$methods" lists every method with its JSON Schemas; a stream has
// "stream": true and its outputSchema describes one item. The reserved method "$cancel"
// cancels the context of a running call, stream or not, by the id it was sent with ("1" and
// 1 are different ids):
//
//	→ {"id": 4, "method": "$cancel", "input": {"id": 3}}
//	← {"id": 4, "output": null}
//
// $cancel replies null even when no call with that id is running, since the call may have
// just finished; the canceled call still sends its own final reply. While a call with an id
// is running, another call with the same id is refused with "duplicate_id".
//
// Inputs tagged ws:"header=..." or ws:"cookie=..." are read from the handshake request, so
// browsers can authenticate with a cookie.
//
// A connection opened with a session of origo/session closes with 1008 when that session
// ends, by a logout, a rotation or its expiry. Config.ConnectionKeys gives connections other
// keys, and CloseConnections closes those with a key. Both stop the subscriptions and cancel
// the running calls, at once in the same process and through origo.Config.Broker on other
// instances. What the broker loses, and an expiry, is found by a check every minute.
//
// When mounted on the web channel, shutdown drains: connections refuse new calls with
// "shutting_down", let running ones finish, then close with 1001. Streams see their context
// canceled as soon as the drain starts; other calls still running when web's ShutdownTimeout
// expires see theirs canceled.
package ws

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// NoTimeout disables Config.IdleTimeout or WriteTimeout. Other fields reject it.
const NoTimeout time.Duration = -1

// Config configures the WebSocket channel. Zero values select the defaults. Invalid
// negative values make Build fail.
//
// Path follows the rule shared by web, ws, and mcp: "" selects the default route and "-"
// mounts no route.
type Config struct {
	AllowedHosts     []string      // exact HTTP Host values beyond loopback, including port when present
	DisableMethods   bool          // disables the reserved $methods and $topics discovery calls
	Path             string        // route on the web server; default "/ws", "-" mounts nothing
	AllowedOrigins   []string      // origins permitted besides the same host and port
	MaxMessageBytes  int64         // default 1 MiB, across fragments; negative is rejected
	MaxInFlight      int           // concurrent calls per connection; default 16, negative is rejected
	IdleTimeout      time.Duration // closes a silent connection; default 60s, pings every half; NoTimeout disables both, other negatives are rejected
	WriteTimeout     time.Duration // default 10s; NoTimeout disables it, other negatives are rejected
	Subprotocols     []string      // accepted Sec-WebSocket-Protocol values, most preferred first
	Compression      bool          // negotiate permessage-deflate (RFC 7692) when the client offers it
	MaxPending       int           // outbound push queue size per connection; default 64, negative is rejected
	MaxSubscriptions int           // concurrent subscriptions per connection; default 32, negative is rejected

	// ConnectionKeys names a connection for CloseConnections, for example by its user:
	//
	//	ConnectionKeys: func(ctx context.Context) []string { return []string{session.UserID(ctx)} }
	//
	// ctx is the handshake's, after the HTTP middleware. Empty keys are ignored. It runs
	// again every minute, concurrently with calls, and the connection closes when a key it
	// had is missing, so it can also check that a token still holds. Return the same keys
	// when it can't tell.
	ConnectionKeys func(ctx context.Context) []string
}

// Reserved methods. Addresses can't contain '$', so they never shadow a command.
const (
	methodsMethod     = "$methods"
	cancelMethod      = "$cancel"
	topicsMethod      = "$topics"
	subscribeMethod   = "$subscribe"
	unsubscribeMethod = "$unsubscribe"
)

// Server is the WebSocket channel. origo.New and origo.Run build it from origo.Config.WS.
type Server struct {
	attached   atomic.Bool
	cfg        Config
	broker     core.Broker
	methods    map[string]*method
	list       []byte // the $methods output, encoded once in Attach
	topics     map[string]*topicSub
	topicsList []byte // the $topics output, encoded once in Attach
	drain      chan struct{}
	drainOnce  sync.Once

	watched      watched
	recheckEvery time.Duration // the constant, except in tests
}

type method struct {
	cmd      *core.Info
	fieldSet *core.FieldSet
}

// New returns a WebSocket channel.
func New(cfg Config) *Server {
	if cfg.Path == "" {
		cfg.Path = "/ws"
	}
	if cfg.MaxMessageBytes == 0 {
		cfg.MaxMessageBytes = 1 << 20
	}
	if cfg.MaxInFlight == 0 {
		cfg.MaxInFlight = 16
	}
	if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = 60 * time.Second
	}
	if cfg.WriteTimeout == 0 {
		cfg.WriteTimeout = 10 * time.Second
	}
	if cfg.MaxPending == 0 {
		cfg.MaxPending = 64
	}
	if cfg.MaxSubscriptions == 0 {
		cfg.MaxSubscriptions = 32
	}
	cfg.AllowedHosts = slices.Clone(cfg.AllowedHosts)
	cfg.AllowedOrigins = slices.Clone(cfg.AllowedOrigins)
	cfg.Subprotocols = slices.Clone(cfg.Subprotocols)
	return &Server{cfg: cfg, drain: make(chan struct{}), recheckEvery: recheckEvery}
}

func (c *Config) validate() error {
	var errs []error
	if c.MaxMessageBytes < 0 {
		errs = append(errs, errors.New("ws: MaxMessageBytes must be nonnegative"))
	}
	if c.MaxInFlight < 0 {
		errs = append(errs, errors.New("ws: MaxInFlight must be nonnegative"))
	}
	if c.IdleTimeout < 0 && c.IdleTimeout != NoTimeout {
		errs = append(errs, errors.New("ws: IdleTimeout must be nonnegative or ws.NoTimeout"))
	}
	if c.WriteTimeout < 0 && c.WriteTimeout != NoTimeout {
		errs = append(errs, errors.New("ws: WriteTimeout must be nonnegative or ws.NoTimeout"))
	}
	if c.MaxPending < 0 {
		errs = append(errs, errors.New("ws: MaxPending must be nonnegative"))
	}
	if c.MaxSubscriptions < 0 {
		errs = append(errs, errors.New("ws: MaxSubscriptions must be nonnegative"))
	}
	return errors.Join(errs...)
}

// Name returns "ws".
func (*Server) Name() string { return "ws" }

// App is what Handler needs from the application.
type App interface {
	Channel(channel.Key, string) (core.Channel, error)
}

// Handler builds the app and returns the WebSocket endpoint, for mounting on any mux.
func Handler(app App) (http.Handler, error) {
	ch, err := app.Channel(channel.Key{}, "ws")
	if err != nil {
		return nil, err
	}
	s, ok := ch.(*Server)
	if !ok {
		return nil, fmt.Errorf("ws: the app's ws channel is %T, not *ws.Server", ch)
	}
	return s, nil
}

// MountHTTP lets web serve the endpoint at Config.Path.
func (s *Server) MountHTTP(channel.Key) (string, http.Handler) {
	if s.cfg.Path == "-" {
		return "", nil
	}
	return s.cfg.Path, s
}

// DrainHTTP starts a graceful shutdown: web calls it once, when it stops serving.
func (s *Server) DrainHTTP(channel.Key) {
	s.drainOnce.Do(func() {
		close(s.drain)
		s.stopListening()
	})
}

func (s *Server) draining() bool {
	select {
	case <-s.drain:
		return true
	default:
		return false
	}
}

type methodInfo struct {
	Method       string       `json:"method"`
	Summary      string       `json:"summary,omitzero"`
	Description  string       `json:"description,omitzero"`
	InputSchema  *core.Schema `json:"inputSchema"`
	OutputSchema *core.Schema `json:"outputSchema,omitzero"`
	Stream       bool         `json:"stream,omitzero"`
}

// Attach plans every method. The core calls it once, at the end of Build.
func (s *Server) Attach(_ channel.Key, b *core.Built) error {
	if s.drain == nil {
		return errors.New("ws: use ws.New to construct a server")
	}
	if err := s.cfg.validate(); err != nil {
		return err
	}
	for _, protocol := range s.cfg.Subprotocols {
		if protocol == "" || strings.ContainsFunc(protocol, func(r rune) bool {
			return !strings.ContainsRune("!#$%&'*+-.^_`|~0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz", r)
		}) {
			return fmt.Errorf("ws: invalid subprotocol %q", protocol)
		}
	}
	if !s.attached.CompareAndSwap(false, true) {
		return errors.New("ws: channel already attached")
	}
	s.methods = map[string]*method{}
	s.topics = map[string]*topicSub{}
	infos := []methodInfo{}
	var errs []error
	for _, cmd := range b.Commands {
		view, ok := cmd.For("ws")
		if !ok {
			continue
		}
		var fields []core.Field
		for _, f := range view.Fields {
			if f.Normal("ws") {
				fields = append(fields, f)
			}
		}
		name := cmd.Address("ws")
		if prev, dup := s.methods[name]; dup {
			errs = append(errs, fmt.Errorf("%s: ws method %q is already used at %s", cmd.At, name, prev.cmd.At))
			continue
		}
		s.methods[name] = &method{cmd: cmd, fieldSet: core.NewFieldSet(fields)}
		if s.cfg.DisableMethods {
			continue
		}
		in := b.Schemas("#/$defs/")
		info := methodInfo{Method: name, Summary: cmd.Doc.Summary, Description: cmd.Doc.Description, InputSchema: in.Object(fields), Stream: cmd.Stream}
		if defs := in.Named(); len(defs) > 0 {
			info.InputSchema.Defs = defs
		}
		if t := cmd.Output().Result; t != nil {
			out := b.Schemas("#/$defs/")
			schema := *out.Type(t)
			if defs := out.Named(); len(defs) > 0 {
				schema.Defs = defs
			}
			info.OutputSchema = &schema
		}
		infos = append(infos, info)
	}
	if err := s.attachTopics(b); err != nil {
		errs = append(errs, err)
	}
	if s.cfg.DisableMethods {
		return errors.Join(errs...)
	}
	slices.SortFunc(infos, func(a, b methodInfo) int { return strings.Compare(a.Method, b.Method) })
	list, err := channel.MarshalJSON(infos, json.Deterministic(true))
	if err != nil {
		errs = append(errs, fmt.Errorf("ws: %s: %w", methodsMethod, err))
	}
	s.list = list
	return errors.Join(errs...)
}

// ServeHTTP performs the RFC 6455 handshake and serves calls until the connection closes.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.drain == nil {
		http.Error(w, "websocket server unavailable", http.StatusServiceUnavailable)
		return
	}
	if !channel.BrowserRequestAllowed(r, s.cfg.AllowedHosts, s.cfg.AllowedOrigins) {
		http.Error(w, "host or origin not allowed", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !hasToken(r.Header, "Connection", "upgrade") || !hasToken(r.Header, "Upgrade", "websocket") ||
		r.Header.Get("Sec-WebSocket-Version") != "13" {
		w.Header().Set("Upgrade", "websocket")
		w.Header().Set("Sec-WebSocket-Version", "13")
		http.Error(w, "websocket upgrade required", http.StatusUpgradeRequired)
		return
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if raw, err := base64.StdEncoding.DecodeString(key); err != nil || len(raw) != 16 {
		http.Error(w, "invalid Sec-WebSocket-Key", http.StatusBadRequest)
		return
	}
	if s.draining() {
		http.Error(w, "server shutting down", http.StatusServiceUnavailable)
		return
	}
	sess, _ := r.Context().Value(channel.ConnectionSessionKey{}).(channel.ConnectionSession)
	keys := s.connectionKeys(r.Context(), sess)
	nc, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "websocket requires HTTP/1.1", http.StatusHTTPVersionNotSupported)
		return
	}
	resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + acceptKey(key) + "\r\n"
	if p := s.subprotocol(r.Header); p != "" {
		resp += "Sec-WebSocket-Protocol: " + p + "\r\n"
	}
	ext, compress := "", false
	if s.cfg.Compression {
		ext, compress = deflateResponse(r.Header)
	}
	if compress {
		resp += "Sec-WebSocket-Extensions: " + ext + "\r\n"
	}
	var handshakeDeadline time.Time // zero clears any deadline net/http left on the hijacked conn
	if s.cfg.WriteTimeout > 0 {
		handshakeDeadline = time.Now().Add(s.cfg.WriteTimeout)
	}
	_ = nc.SetWriteDeadline(handshakeDeadline)
	_, err = brw.WriteString(resp + "\r\n")
	if err == nil {
		err = brw.Flush()
	}
	if err != nil {
		_ = nc.Close()
		return
	}
	s.serve(r, keys, &conn{br: brw.Reader, nc: nc, maxMessage: s.cfg.MaxMessageBytes, idleTimeout: max(s.cfg.IdleTimeout, 0),
		writeTimeout: max(s.cfg.WriteTimeout, 0), deflate: compress})
}

// subprotocol picks the first of Config.Subprotocols the client offers (RFC 6455 section 4.2.2).
func (s *Server) subprotocol(h http.Header) string {
	for _, p := range s.cfg.Subprotocols {
		for _, v := range h.Values("Sec-WebSocket-Protocol") {
			for offered := range strings.SplitSeq(v, ",") {
				if strings.TrimSpace(offered) == p {
					return p
				}
			}
		}
	}
	return ""
}

// deflateResponse accepts the first permessage-deflate offer the server can honour. Both
// sides drop the compression context after every message, so a connection holds no
// compressor state between messages.
func deflateResponse(h http.Header) (string, bool) {
	for _, v := range h.Values("Sec-WebSocket-Extensions") {
		for offer := range strings.SplitSeq(v, ",") {
			name, params, _ := strings.Cut(offer, ";")
			if strings.TrimSpace(name) != "permessage-deflate" {
				continue
			}
			if resp, ok := deflateParams(params); ok {
				return resp, true
			}
		}
	}
	return "", false
}

func deflateParams(params string) (string, bool) {
	resp := "permessage-deflate; server_no_context_takeover; client_no_context_takeover"
	seen := map[string]bool{}
	for p := range strings.SplitSeq(params, ";") {
		k, v, hasValue := strings.Cut(strings.TrimSpace(p), "=")
		k, v = strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"`)
		if k == "" && !hasValue {
			continue
		}
		if seen[k] {
			return "", false
		}
		seen[k] = true
		switch k {
		case "server_no_context_takeover", "client_no_context_takeover":
			if hasValue {
				return "", false
			}
		case "server_max_window_bits":
			// compress/flate always uses a 32 KiB window, which is 15 bits.
			if v != "15" {
				return "", false
			}
			resp += "; server_max_window_bits=15"
		case "client_max_window_bits":
			if n, err := strconv.Atoi(v); hasValue && (err != nil || n < 8 || n > 15) {
				return "", false
			}
		default:
			return "", false
		}
	}
	return resp, true
}

func hasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for t := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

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
// The reserved method "$methods" lists every method with its JSON Schemas.
//
// Inputs tagged ws:"header=..." or ws:"cookie=..." are read from the handshake request, so
// browsers can authenticate with a cookie.
//
// When mounted on the web channel, shutdown drains: connections refuse new calls with
// "shutting_down", let running ones finish, then close with 1001. Calls still running when
// web's ShutdownTimeout expires see their context canceled.
package ws

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/origo-go/origo/core"
	"github.com/origo-go/origo/internal/channel"
)

// Config configures the WebSocket channel. Zero values select the defaults.
type Config struct {
	DisableMethods  bool          // disables the reserved $methods discovery call
	Path            string        // route on the web server; default "/ws", "-" mounts nothing
	AllowedOrigins  []string      // additional permitted HTTP origins
	MaxMessageBytes int64         // default 1 MiB, across fragments
	MaxInFlight     int           // concurrent calls per connection; default 16
	IdleTimeout     time.Duration // closes a silent connection; default 60s, pings every half
	WriteTimeout    time.Duration // default 10s
	Subprotocols    []string      // accepted Sec-WebSocket-Protocol values, most preferred first
	Compression     bool          // negotiate permessage-deflate (RFC 7692) when the client offers it
}

// methodsMethod lists the methods. Addresses can't contain '$', so it never shadows a command.
const methodsMethod = "$methods"

// Server is the channel. Pass it to core.New.
type Server struct {
	attached  atomic.Bool
	cfg       Config
	methods   map[string]*method
	list      []byte // the $methods output, encoded once in Attach
	drain     chan struct{}
	drainOnce sync.Once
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
	if cfg.MaxMessageBytes <= 0 {
		cfg.MaxMessageBytes = 1 << 20
	}
	if cfg.MaxInFlight <= 0 {
		cfg.MaxInFlight = 16
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 60 * time.Second
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = 10 * time.Second
	}
	return &Server{cfg: cfg, drain: make(chan struct{})}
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
	s.drainOnce.Do(func() { close(s.drain) })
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
}

// Attach plans every method. The core calls it once, at the end of Build.
func (s *Server) Attach(_ channel.Key, b *core.Built) error {
	if !s.attached.CompareAndSwap(false, true) {
		return errors.New("ws: channel already attached")
	}
	s.methods = map[string]*method{}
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
		info := methodInfo{Method: name, Summary: cmd.Doc.Summary, Description: cmd.Doc.Description, InputSchema: in.Object(fields)}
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
	if !s.originAllowed(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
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
	_ = nc.SetWriteDeadline(time.Now().Add(s.cfg.WriteTimeout))
	_, err = brw.WriteString(resp + "\r\n")
	if err == nil {
		err = brw.Flush()
	}
	if err != nil {
		_ = nc.Close()
		return
	}
	s.serve(r, &conn{br: brw.Reader, nc: nc, maxMessage: s.cfg.MaxMessageBytes, idleTimeout: s.cfg.IdleTimeout,
		writeTimeout: s.cfg.WriteTimeout, deflate: compress})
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

func (s *Server) serve(r *http.Request, c *conn) {
	defer c.nc.Close()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// On drain, stop reading once no call is running; calls still answer until ctx ends.
	var (
		mu       sync.Mutex
		active   int
		draining bool
		idle     = make(chan struct{})
	)
	go func() {
		select {
		case <-ctx.Done():
		case <-s.drain:
			mu.Lock()
			draining = true
			if active == 0 {
				close(idle)
			}
			mu.Unlock()
			select {
			case <-idle:
			case <-ctx.Done():
			}
		}
		c.stop()
	}()
	go func() {
		t := time.NewTicker(s.cfg.IdleTimeout / 2)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if c.write(opPing, nil) != nil {
					cancel()
					return
				}
			}
		}
	}()

	var wg sync.WaitGroup
	sem := make(chan struct{}, s.cfg.MaxInFlight)
	writeMessage := func(op byte, payload []byte) bool {
		if c.writeMessage(op, payload) != nil {
			cancel()
			return false
		}
		return true
	}
	var readErr error
loop:
	for ctx.Err() == nil {
		op, msg, err := c.readMessage()
		if err != nil {
			readErr = err
			break
		}
		req, err := parseRequest(msg)
		if err != nil {
			if !writeMessage(op, encodeError(req.ID, err)) {
				break
			}
			continue
		}
		if req.Method == methodsMethod && !s.cfg.DisableMethods {
			if !writeMessage(op, reply(req.ID, "output", s.list)) {
				break
			}
			continue
		}
		m := s.methods[req.Method]
		if m == nil {
			if !writeMessage(op, encodeError(req.ID, errUnknownMethod)) {
				break
			}
			continue
		}
		mu.Lock()
		if draining || s.draining() {
			mu.Unlock()
			if !writeMessage(op, encodeError(req.ID, errShuttingDown)) {
				break
			}
			continue
		}
		select {
		case sem <- struct{}{}:
		default:
			mu.Unlock()
			if !writeMessage(op, encodeError(req.ID, errBusy)) {
				break loop
			}
			continue
		}
		active++
		mu.Unlock()
		wg.Go(func() {
			writeMessage(op, s.call(ctx, r, m, req))
			mu.Lock()
			<-sem
			active--
			if draining && active == 0 {
				close(idle)
			}
			mu.Unlock()
		})
	}
	shutdown := r.Context().Err() != nil || s.draining()
	cancel()
	wg.Wait()

	var ce *closeError
	switch {
	case errors.Is(readErr, errPeerClosed):
	case shutdown:
		_ = c.close(closeGoingAway, "server shutting down")
	case errors.As(readErr, &ce):
		_ = c.close(ce.code, ce.reason)
	case isTimeout(readErr):
		_ = c.close(closeGoingAway, "idle timeout")
	}
}

func isTimeout(err error) bool {
	ne, ok := errors.AsType[net.Error](err)
	return ok && ne.Timeout()
}

type request struct {
	ID     jsontext.Value `json:"id"`
	Method string         `json:"method"`
	Input  jsontext.Value `json:"input"`
}

var (
	errBadRequest    = core.ChannelError(channel.Key{}, core.CategoryInvalid, "bad_request", `a message is {"id": string or number, "method": string, "input": object}`)
	errUnknownMethod = core.ChannelError(channel.Key{}, core.CategoryNotFound, "unknown_method", "unknown method")
	errBusy          = core.ChannelError(channel.Key{}, core.CategoryLimited, "busy", "too many in-flight calls")
	errShuttingDown  = core.ChannelError(channel.Key{}, core.CategoryUnavailable, "shutting_down", "the server is shutting down")
)

// parseRequest decodes a call. On error, the returned request still carries a valid ID when it had one.
func parseRequest(msg []byte) (request, error) {
	var req request
	if err := channel.UnmarshalJSONStrict(msg, &req); err != nil {
		return request{}, errBadRequest
	}
	if k := req.ID.Kind(); len(req.ID) > 0 && k != '"' && k != '0' {
		return request{}, errBadRequest
	}
	if req.Method == "" {
		return req, errBadRequest
	}
	return req, nil
}

func (s *Server) call(ctx context.Context, r *http.Request, m *method, req request) []byte {
	in := bytes.TrimSpace(req.Input)
	if bytes.Equal(in, []byte("null")) {
		in = nil
	}
	var (
		read     func(string) (channel.Raw, bool, error)
		readErr  error
		readOnce bool
	)
	out, err := m.cmd.Run(channel.Key{}, ctx, "ws", channel.Request{
		Read: func(field string) (channel.Raw, bool, error) {
			if !readOnce {
				readOnce = true
				read, readErr = core.ReadJSONSet(channel.Key{}, in, m.fieldSet)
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
			_, err := core.ReadJSONSet(channel.Key{}, in, nil)
			return err
		},
		Outside: func(kind, name string) ([]string, bool) {
			var v []string
			switch kind {
			case "header":
				v = r.Header.Values(name)
			case "cookie":
				for _, c := range r.CookiesNamed(name) {
					v = append(v, c.Value)
				}
			}
			return v, len(v) > 0
		},
	})
	if err != nil {
		return encodeError(req.ID, err)
	}
	result := []byte("null")
	if info := m.cmd.Output(); info.Result != nil {
		b, err := channel.MarshalJSON(info.Of(out))
		if err != nil {
			slog.ErrorContext(ctx, "the output can't be JSON", "command", m.cmd.String(), "error", err)
			return encodeError(req.ID, core.Internal)
		}
		result = b
	}
	return reply(req.ID, "output", result)
}

func reply(id jsontext.Value, key string, value []byte) []byte {
	if len(id) == 0 {
		id = jsontext.Value("null")
	}
	b := make([]byte, 0, len(id)+len(key)+len(value)+12)
	b = append(b, `{"id":`...)
	b = append(b, id...)
	b = append(b, `,"`...)
	b = append(b, key...)
	b = append(b, `":`...)
	b = append(b, value...)
	return append(b, '}')
}

func encodeError(id jsontext.Value, err error) []byte {
	pub, ok := errors.AsType[*core.Error](err)
	if !ok || pub == nil {
		pub = core.Internal
	}
	body, encErr := errorBody(pub, true)
	if encErr != nil {
		if body, encErr = errorBody(pub, false); encErr != nil {
			body, _ = errorBody(core.Internal, false)
		}
	}
	return reply(id, "error", body)
}

func errorBody(pub *core.Error, data bool) ([]byte, error) {
	var buf bytes.Buffer
	enc := jsontext.NewEncoder(&buf)
	tokens := []jsontext.Token{
		jsontext.BeginObject,
		jsontext.String("category"), jsontext.String(string(pub.Category)),
		jsontext.String("code"), jsontext.String(pub.Code),
		jsontext.String("message"), jsontext.String(pub.Message),
	}
	for _, t := range tokens {
		if err := enc.WriteToken(t); err != nil {
			return nil, err
		}
	}
	if len(pub.Fields) > 0 {
		if err := enc.WriteToken(jsontext.String("errors")); err != nil {
			return nil, err
		}
		if err := channel.MarshalJSONEncode(enc, pub.Fields); err != nil {
			return nil, err
		}
	}
	if data && pub.Data != nil {
		for _, step := range []func() error{
			func() error { return enc.WriteToken(jsontext.String("data")) },
			func() error { return enc.WriteToken(jsontext.BeginObject) },
			func() error { return pub.WriteBody(enc) },
			func() error { return enc.WriteToken(jsontext.EndObject) },
		} {
			if err := step(); err != nil {
				return nil, err
			}
		}
	}
	if err := enc.WriteToken(jsontext.EndObject); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(buf.Bytes()), nil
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

// originAllowed protects against cross-site WebSocket hijacking: browsers always send Origin.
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

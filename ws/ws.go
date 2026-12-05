// Package ws is the WebSocket channel: every command with a WS address is a method callable
// over one RFC 6455 connection. It mounts on the web server (Config.Path, default "/ws") or
// serves through Handler.
//
// Each text message is a call, and calls on one connection run concurrently:
//
//	→ {"id": 1, "method": "todo.create", "input": {"title": "Milk"}}
//	← {"id": 1, "output": {"id": 7, "title": "Milk"}}
//	← {"id": 2, "error": {"category": "invalid", "code": "invalid_input", "message": "...", "errors": [...]}}
//
// Inputs tagged ws:"header=..." or ws:"cookie=..." are read from the handshake request, so
// browsers can authenticate with a cookie.
package ws

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gowuwu/gowuwu/core"
	"github.com/gowuwu/gowuwu/internal/channel"
)

// Config configures the WebSocket channel. Zero values select the defaults.
type Config struct {
	Path            string        // route on the web server; default "/ws", "-" mounts nothing
	AllowedOrigins  []string      // accepted besides localhost, 127.0.0.1 and ::1 when Origin is sent
	MaxMessageBytes int64         // default 1 MiB, across fragments
	MaxInFlight     int           // concurrent calls per connection; default 16
	IdleTimeout     time.Duration // closes a silent connection; default 60s, pings every half
	WriteTimeout    time.Duration // default 10s
}

// Server is the channel. Pass it to core.New.
type Server struct {
	cfg     Config
	methods map[string]*method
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
	return &Server{cfg: cfg}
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

// Attach plans every method. The core calls it once, at the end of Build.
func (s *Server) Attach(_ channel.Key, b *core.Built) error {
	s.methods = map[string]*method{}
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
	}
	return errors.Join(errs...)
}

// ServeHTTP performs the RFC 6455 handshake and serves calls until the connection closes.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.originAllowed(r.Header.Get("Origin")) {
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
	nc, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "websocket requires HTTP/1.1", http.StatusHTTPVersionNotSupported)
		return
	}
	_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " +
		acceptKey(key) + "\r\n\r\n")
	if err := brw.Flush(); err != nil {
		_ = nc.Close()
		return
	}
	s.serve(r, nc, brw.Reader)
}

func (s *Server) serve(r *http.Request, nc net.Conn, br *bufio.Reader) {
	defer nc.Close()
	c := &conn{br: br, nc: nc, maxMessage: s.cfg.MaxMessageBytes, idleTimeout: s.cfg.IdleTimeout, writeTimeout: s.cfg.WriteTimeout}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// ponytail: shutdown cancels in-flight calls and closes with 1001; drain them first if
	// clients can't retry.
	go func() {
		<-ctx.Done()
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
					return
				}
			}
		}
	}()

	var wg sync.WaitGroup
	sem := make(chan struct{}, s.cfg.MaxInFlight)
	var readErr error
	for {
		msg, err := c.readMessage()
		if err != nil {
			readErr = err
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-sem }()
			_ = c.write(opText, s.dispatch(ctx, r, msg))
		})
	}
	shutdown := r.Context().Err() != nil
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
)

func (s *Server) dispatch(ctx context.Context, r *http.Request, msg []byte) []byte {
	var req request
	if err := channel.UnmarshalJSON(msg, &req); err != nil {
		return encodeError(nil, errBadRequest)
	}
	if k := req.ID.Kind(); len(req.ID) > 0 && k != '"' && k != '0' {
		return encodeError(nil, errBadRequest)
	}
	if req.Method == "" {
		return encodeError(req.ID, errBadRequest)
	}
	m := s.methods[req.Method]
	if m == nil {
		return encodeError(req.ID, errUnknownMethod)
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
				in := bytes.TrimSpace(req.Input)
				if string(in) == "null" {
					in = nil
				}
				read, readErr = core.ReadJSONSet(channel.Key{}, in, m.fieldSet)
			}
			if readErr != nil {
				return channel.Raw{}, false, readErr
			}
			return read(field)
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

// Package web is the HTTP channel: it serves commands over net/http and
// describes them as an OpenAPI 3.1.0 document.
package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"mime"
	"net"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/term"
)

// ErrShutdownTimeout is returned by Serve when handlers are still running after
// the shutdown grace period, even after their request contexts were canceled.
var ErrShutdownTimeout = errors.New("web: shutdown timed out with requests still in flight")

// Mount registers an arbitrary http.Handler on a path or subtree prefix
// (for example "/assets/", "/debug/pprof/", or "/metrics") across all HTTP methods.
type Mount struct {
	Path    string
	Handler http.Handler
}

// Config configures the HTTP channel. Zero values select the defaults.
type Config struct {
	Addr                  string        // default ":8080"
	Title                 string        // of the OpenAPI document (default "API")
	Version               string        // of the OpenAPI document (default "0.0.0")
	Description           string        // of the OpenAPI document
	MaxBodyBytes          int64         // default 1 MiB
	ReadHeaderTimeout     time.Duration // default 5s
	ReadTimeout           time.Duration // default 30s
	WriteTimeout          time.Duration // default 0: no limit, so streams and WebSockets stay open
	IdleTimeout           time.Duration // default 60s
	MaxHeaderBytes        int           // default 0: net/http's 1 MiB
	ShutdownTimeout       time.Duration // default 10s
	OpenAPIPath           string        // default "/openapi.json"; "-" registers no route
	DisableOpenAPI        bool          // registers no OpenAPI route; Spec still works
	Docs                  *DocsConfig   // optional interactive OpenAPI UI or custom renderer
	DisableStartupMessage bool          // suppress the startup banner printed when Serve starts
	StartupOutput         io.Writer     // startup banner destination (default: os.Stderr)

	// Mounts registers arbitrary http.Handlers on exact paths or subtree prefixes
	// (for example "/assets/", "/debug/pprof/", or "/metrics") across all HTTP methods.
	Mounts []Mount
	// Middleware wraps the whole mux. Middleware[0] is the outermost.
	Middleware []func(http.Handler) http.Handler
	// CrossOrigin, when set, rejects cross-origin unsafe requests (CSRF) before any Middleware runs.
	CrossOrigin *http.CrossOriginProtection
	// OnReady is called once, with the bound address, when the listener is open.
	OnReady func(addr string)
}

type mountedRoute struct {
	label string
	path  string
}

type paddedCounter struct {
	v atomic.Int64
	_ [56]byte
}

type staticRoute struct {
	ep *endpoint
	h  http.Handler
}

// Server is the HTTP channel. Pass it to core.New.
type Server struct {
	cfg               Config
	attached          atomic.Bool
	mux               *http.ServeMux
	staticRoutes      [7]map[string]staticRoute
	paramRoutes       [7]*routeNode
	disableParam      [7]bool
	paramMountOverlap [7]bool
	mountExact        map[string]bool
	mountSubtrees     []string
	handler           http.Handler
	spec              []byte
	specErr           error
	specOnce          sync.Once
	specBuilt         *core.Built
	specEndpoints     []*endpoint
	paths             map[string]string
	configMounted     bool
	inFlight          [64]paddedCounter
	routeCount        int
	openAPIRoute      string
	docsRoute         string
	mounts            []mountedRoute
	drainers          []channel.HTTPDrainer
	channels          []string
}

// New returns the HTTP channel.
func New(cfg Config) *Server {
	if cfg.Addr == "" {
		cfg.Addr = ":8080"
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 1 << 20
	}
	if cfg.ReadHeaderTimeout <= 0 {
		cfg.ReadHeaderTimeout = 5 * time.Second
	}
	if cfg.ReadTimeout <= 0 {
		cfg.ReadTimeout = 30 * time.Second
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 60 * time.Second
	}
	if cfg.ShutdownTimeout <= 0 {
		cfg.ShutdownTimeout = 10 * time.Second
	}
	if cfg.OpenAPIPath == "" {
		cfg.OpenAPIPath = "/openapi.json"
	}
	return &Server{cfg: cfg}
}

// Name is the channel name.
func (*Server) Name() string { return "http" }

// App is any app made by core.New.
type App interface {
	Channel(channel.Key, string) (core.Channel, error)
}

// Handler builds the app and returns its routes. It opens no port.
//
// Unmatched requests get the mux's 404 or 405 as application/problem+json (codes
// "not_found" and "method_not_allowed"); a 405 keeps its Allow header and a HEAD gets
// no body. Routes, raw Handlers and mounted channels answer for themselves.
//
// Output fields tagged http:"header=..." are written only when non-zero, so an int 0
// or a false sends nothing. Use a pointer field (*int, *bool, ...) to send an explicit
// zero: a nil pointer sends nothing (or the default:"..." tag), a non-nil one always
// sends its value. Headers set with core.SetResponseHeader or core.AddResponseHeader
// are written on success and on every error reply (4xx and 5xx) alike; on errors they
// are applied first, so a header declared on the returned error, such as Retry-After,
// wins over a SetResponseHeader of the same name.
func Handler(app App) (http.Handler, error) {
	s, err := server(app)
	if err != nil {
		return nil, err
	}
	return s.handler, nil
}

// Spec builds the app and returns a copy of its OpenAPI document.
//
// Spec, Handler, Commands and Build all wait for the app's single Build. Never call
// them from an OnBuild or OnOpenAPI hook of the same app: the hook runs inside that
// Build, so the call waits for itself and deadlocks. A hook gets everything it needs
// as its argument (*core.Info or *openapi.Document).
func Spec(app App) ([]byte, error) {
	s, err := server(app)
	if err != nil {
		return nil, err
	}
	s.specOnce.Do(func() {
		if s.specBuilt != nil {
			s.spec, s.specErr = s.document(s.specBuilt, s.specEndpoints)
			s.specBuilt = nil
			s.specEndpoints = nil
		}
	})
	if s.specErr != nil {
		return nil, s.specErr
	}
	return slices.Clone(s.spec), nil
}

func server(app App) (*Server, error) {
	ch, err := app.Channel(channel.Key{}, "http")
	if err != nil {
		return nil, err
	}
	s, ok := ch.(*Server)
	if !ok || s.handler == nil {
		return nil, errors.New("web: the app's http channel is not a *web.Server")
	}
	return s, nil
}

func stripRegisteredAt(s string) string {
	const prefix = " (registered at "
	i := strings.Index(s, prefix)
	if i < 0 {
		return s
	}
	end := strings.IndexByte(s[i+len(prefix):], ')')
	if end < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	b.WriteString(s[:i])
	rest := s[i+len(prefix)+end+1:]
	for {
		i = strings.Index(rest, prefix)
		if i < 0 {
			b.WriteString(rest)
			return b.String()
		}
		end = strings.IndexByte(rest[i+len(prefix):], ')')
		if end < 0 {
			b.WriteString(rest)
			return b.String()
		}
		b.WriteString(rest[:i])
		rest = rest[i+len(prefix)+end+1:]
	}
}

// handle registers a route. net/http panics on conflicting patterns: report them instead.
func (s *Server) handle(at, pattern string, h http.Handler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s: %s: %s", at, pattern, stripRegisteredAt(fmt.Sprint(r)))
		}
	}()
	s.mux.Handle(pattern, h)
	return nil
}

// Attach plans every command. The core calls it once during Build.
func (s *Server) Attach(_ channel.Key, b *core.Built) error {
	if !s.attached.CompareAndSwap(false, true) {
		return errors.New("web: this Server is already attached to an app; call web.New for each app")
	}
	s.mux = http.NewServeMux()
	s.paramMountOverlap = [7]bool{}
	s.mountExact = nil
	s.mountSubtrees = nil
	s.paths = map[string]string{}
	s.mounts = nil
	s.openAPIRoute = ""
	s.docsRoute = ""
	s.channels = nil
	for _, chName := range channel.Names {
		if b.HasChannel(channel.Key{}, chName) {
			s.channels = append(s.channels, chName)
		}
	}
	var errs []error
	var endpoints []*endpoint
	var getParams []*endpoint
	registered := map[[2]string]bool{}
	hasHeadWildcard := false
	for _, cmd := range b.Commands {
		e, err := newEndpoint(cmd, s.cfg.MaxBodyBytes)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", cmd.At, err))
			continue
		}
		if e.raw == nil {
			endpoints = append(endpoints, e)
		}
		if err := s.registerRoute(cmd.At, e.pattern, e.path, e); err != nil {
			errs = append(errs, err)
			continue
		}
		registered[[2]string{e.method, e.path}] = true
		hasWildcard := strings.Contains(e.path, "{")
		hasHeadWildcard = hasHeadWildcard || e.method == http.MethodHead && hasWildcard
		if !hasWildcard && !strings.Contains(e.path, "%") {
			s.addStaticRoute(e.method, e.path, e)
			continue
		}
		idx := methodIndex(e.method)
		if hasWildcard && idx >= 0 && s.addParamRoute(idx, e) {
			if e.method == http.MethodGet {
				getParams = append(getParams, e)
			}
			continue
		}
		s.disableParamFor(e.method)
	}
	const headIdx = 1
	if !s.disableParam[headIdx] && !hasHeadWildcard {
		for _, e := range getParams {
			if !registered[[2]string{http.MethodHead, e.path}] {
				s.addParamRoute(headIdx, e)
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	s.routeCount = len(b.Commands)
	openAPIEnabled := !s.cfg.DisableOpenAPI && s.cfg.OpenAPIPath != "-"
	if openAPIEnabled || s.cfg.Docs != nil {
		spec, err := s.document(b, endpoints)
		if err != nil {
			return err
		}
		s.spec = spec
	} else {
		// Validate duplicate OpenAPI paths at Build time even when document generation is deferred.
		if err := validateOpenAPIPaths(endpoints); err != nil {
			return err
		}
		s.specBuilt = b
		s.specEndpoints = endpoints
	}
	if openAPIEnabled {
		p := s.cfg.OpenAPIPath
		if err := s.checkExclusivePath(p, "web: OpenAPIPath"); err != nil {
			return err
		}
		pattern := routePattern(http.MethodGet, p)
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Pattern = pattern
			w.Header()["Content-Type"] = contentTypeJSON
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			_, _ = w.Write(s.spec)
		})
		if err := s.registerRoute("OpenAPI", pattern, p, h); err != nil {
			return err
		}
		s.addStaticRoute(http.MethodGet, p, h)
		s.openAPIRoute = p
	}
	if err := s.attachDocs(); err != nil {
		return err
	}
	var h http.Handler = http.HandlerFunc(s.route)
	for _, mw := range slices.Backward(s.cfg.Middleware) { // [0] ends up outermost
		if mw != nil {
			h = mw(h)
		}
	}
	if s.cfg.CrossOrigin != nil {
		h = s.cfg.CrossOrigin.Handler(h)
	}
	s.handler = s.track(h)
	return nil
}

func (s *Server) addStaticRoute(method, path string, h http.Handler) {
	if !isCleanPath(path) || strings.Contains(path, "{") {
		s.disableParamFor(method)
		return
	}
	idx := methodIndex(method)
	if idx < 0 {
		return
	}
	if s.staticRoutes[idx] == nil {
		s.staticRoutes[idx] = map[string]staticRoute{}
	}
	var sr staticRoute
	if ep, ok := h.(*endpoint); ok && ep.raw == nil {
		sr.ep = ep
	} else {
		sr.h = h
	}
	s.staticRoutes[idx][path] = sr
	const headIdx = 1
	if method == http.MethodGet {
		if _, exists := s.staticRoutes[headIdx][path]; !exists {
			s.addStaticRoute(http.MethodHead, path, h)
		}
	}
}

func (s *Server) addParamRoute(idx int, e *endpoint) bool {
	if s.paramRoutes[idx] == nil {
		s.paramRoutes[idx] = new(routeNode)
	}
	return s.paramRoutes[idx].add(e.path, e)
}

// disableParamFor lets ServeMux arbitrate routes the trie cannot represent.
func (s *Server) disableParamFor(method string) {
	if method == "" {
		for i := range s.disableParam {
			s.disableParam[i] = true
		}
	} else if idx := methodIndex(method); idx >= 0 {
		s.disableParam[idx] = true
		if method == http.MethodGet {
			s.disableParam[1] = true
		}
	}
}

func (s *Server) matchesMount(path string) bool {
	if len(s.mountExact) > 0 && s.mountExact[path] {
		return true
	}
	for _, prefix := range s.mountSubtrees {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

func methodIndex(method string) int {
	switch method {
	case http.MethodGet:
		return 0
	case http.MethodHead:
		return 1
	case http.MethodPost:
		return 2
	case http.MethodPut:
		return 3
	case http.MethodPatch:
		return 4
	case http.MethodDelete:
		return 5
	case http.MethodOptions:
		return 6
	default:
		return -1
	}
}

func isCleanPath(p string) bool {
	if p == "" || p[0] != '/' {
		return false
	}
	prevSlash := true
	for i := 1; i < len(p); i++ {
		c := p[i]
		if c == '%' {
			return false
		}
		if prevSlash && (c == '/' || c == '.') {
			return false
		}
		prevSlash = c == '/'
	}
	return true
}

func requestURIHasPercent(uri string) bool {
	for i := range len(uri) {
		c := uri[i]
		if c == '?' {
			return false
		}
		if c == '%' {
			return true
		}
	}
	return false
}

// route serves static and single-segment parameter routes directly and falls back to the mux via a pooled probeWriter
// so unmatched 404/405 responses can be rewritten as problem+json without matching twice.
func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	if r.RequestURI == "*" {
		s.mux.ServeHTTP(w, r)
		return
	}
	if r.URL != nil && (r.URL.RawPath == "" || r.URL.RawPath == r.URL.Path) {
		if idx := methodIndex(r.Method); idx >= 0 {
			if sr, ok := s.staticRoutes[idx][r.URL.Path]; ok {
				if sr.ep != nil {
					sr.ep.serveMatched(w, r, nil)
				} else {
					sr.h.ServeHTTP(w, r)
				}
				return
			}
			if root := s.paramRoutes[idx]; root != nil && !s.disableParam[idx] && isCleanPath(r.URL.Path) &&
				(!s.paramMountOverlap[idx] || !s.matchesMount(r.URL.Path)) &&
				!requestURIHasPercent(r.RequestURI) {
				var vals [maxFastParams]string
				if ep, n := root.match(r.URL.Path, &vals); ep != nil {
					ep.serveMatched(w, r, vals[:n])
					return
				}
			}
		}
	}
	pw := getProbeWriter(w)
	defer putProbeWriter(pw)
	s.mux.ServeHTTP(pw, r)
	if !pw.handled {
		writeUnrouted(w, r, pw)
	}
}

// writeUnrouted writes the mux's unmatched response: 404/405 become problem+json, while redirects pass through.
func writeUnrouted(w http.ResponseWriter, r *http.Request, pw *probeWriter) {
	var code, detail string
	switch pw.code {
	case http.StatusNotFound:
		code, detail = "not_found", "no route matches the request"
	case http.StatusMethodNotAllowed:
		code, detail = "method_not_allowed", "the method is not allowed for this path"
		w.Header().Set("Allow", pw.header.Get("Allow"))
	default:
		if len(pw.header) > 0 {
			maps.Copy(w.Header(), pw.header)
		}
		if pw.code != 0 {
			w.WriteHeader(pw.code)
		}
		if pw.body.Len() > 0 {
			_, _ = w.Write(pw.body.Bytes())
		}
		return
	}
	buf := getBuffer()
	defer putBuffer(buf)
	_ = encodeProblem(buf, pw.code, code, detail, nil, false)
	w.Header()["Content-Type"] = contentTypeProblem
	w.Header()["X-Content-Type-Options"] = nosniffHeader
	w.WriteHeader(pw.code)
	if r.Method != http.MethodHead {
		_, _ = w.Write(buf.Bytes())
	}
}

type probeWriter struct {
	http.ResponseWriter
	header  http.Header
	body    bytes.Buffer
	code    int
	handled bool
}

var probePool = sync.Pool{New: func() any { return new(probeWriter) }}

func getProbeWriter(w http.ResponseWriter) *probeWriter {
	pw := probePool.Get().(*probeWriter)
	pw.ResponseWriter = w
	return pw
}

func putProbeWriter(pw *probeWriter) {
	pw.ResponseWriter = nil
	clear(pw.header)
	if pw.body.Cap() > 4<<10 {
		pw.body = bytes.Buffer{}
	} else {
		pw.body.Reset()
	}
	pw.code = 0
	pw.handled = false
	probePool.Put(pw)
}

func (w *probeWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header, 4)
	}
	return w.header
}

func (w *probeWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}

func (w *probeWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	if w.code == http.StatusNotFound || w.code == http.StatusMethodNotAllowed {
		return len(p), nil
	}
	return w.body.Write(p)
}

func routePattern(method, path string) string {
	pattern := path
	if method != "" {
		pattern = method + " " + path
	}
	if strings.HasSuffix(path, "/") {
		pattern += "{$}" // only its own path, not the whole subtree
	}
	return pattern
}

func (s *Server) checkExclusivePath(path, label string) error {
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("%s %q must start with /", label, path)
	}
	if s.paths != nil {
		if prev, taken := s.paths[path]; taken {
			return fmt.Errorf("%s %q is already used at %s", label, path, prev)
		}
	}
	return nil
}

func (*Server) markHandled(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pw, ok := w.(*probeWriter); ok {
			pw.handled = true
			w = pw.ResponseWriter
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Server) registerRoute(at, pattern, path string, h http.Handler) error {
	if err := s.handle(at, pattern, s.markHandled(h)); err != nil {
		return err
	}
	if s.paths != nil {
		if _, taken := s.paths[path]; !taken {
			s.paths[path] = at
		}
	}
	return nil
}

func (s *Server) attachDocs() error {
	if s.cfg.Docs == nil {
		return nil
	}
	docsPath := s.cfg.Docs.Path
	if docsPath == "" {
		docsPath = defaultDocsPath
	}
	if err := s.checkExclusivePath(docsPath, "web: Docs.Path"); err != nil {
		return err
	}
	var specURL string
	if !s.cfg.DisableOpenAPI && s.cfg.OpenAPIPath != "-" {
		specURL = s.cfg.OpenAPIPath
	}
	if s.cfg.Docs.Renderer == nil && specURL == "" {
		return errors.New("web: Docs with default SwaggerUI requires an active OpenAPI route")
	}
	renderer := s.cfg.Docs.Renderer
	if renderer == nil {
		renderer = SwaggerUI()
	}
	title := s.cfg.Title
	if title == "" {
		title = defaultDocsTitle
	}
	info := DocsInfo{
		Title:   title,
		SpecURL: specURL,
		Spec:    slices.Clone(s.spec),
	}
	docs := renderer(info)
	if docs == nil {
		return errors.New("web: Docs.Renderer returned a nil handler")
	}
	pattern := routePattern(http.MethodGet, docsPath)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Pattern = pattern
		w.Header().Set("X-Content-Type-Options", "nosniff")
		docs.ServeHTTP(w, r)
	})
	if err := s.registerRoute("OpenAPI Docs", pattern, docsPath, h); err != nil {
		return err
	}
	s.addStaticRoute(http.MethodGet, docsPath, h)
	s.docsRoute = docsPath
	return nil
}

func (s *Server) mountHandler(at, label, path string, h http.Handler) error {
	if path == "" {
		return fmt.Errorf("%s: path must not be empty", at)
	}
	if h == nil {
		return fmt.Errorf("%s %q: nil handler", at, path)
	}
	if err := s.checkExclusivePath(path, at+": path"); err != nil {
		return err
	}
	if err := s.registerRoute(at, path, path, h); err != nil {
		return err
	}
	s.dropStaticRoutes(path)
	if strings.HasSuffix(path, "/") {
		s.mountSubtrees = append(s.mountSubtrees, path)
	}
	if s.mountExact == nil {
		s.mountExact = map[string]bool{}
	}
	s.mountExact[strings.TrimSuffix(path, "/")] = true
	if strings.ContainsAny(path, "{%") {
		s.disableParamFor("")
	}
	s.mounts = append(s.mounts, mountedRoute{label: label, path: path})
	return nil
}

// Mount adds configured Mounts and the handlers of other channels, such as MCP, after every Attach.
func (s *Server) Mount(_ channel.Key, mounters []channel.HTTPMounter) error {
	if s.mux == nil {
		return errors.New("web: Mount before Attach")
	}
	if s.paths == nil {
		s.paths = map[string]string{}
	}
	// Release the build-time path conflict map once all mounts are registered.
	defer func() { s.paths = nil }()
	var errs []error
	if !s.configMounted {
		s.configMounted = true
		for i, m := range s.cfg.Mounts {
			at := fmt.Sprintf("web: Mounts[%d]", i)
			if err := s.mountHandler(at, "Mount", m.Path, m.Handler); err != nil {
				errs = append(errs, err)
			}
		}
	}
	for _, m := range mounters {
		path, h := m.MountHTTP(channel.Key{})
		if path == "" || h == nil {
			continue
		}
		at := fmt.Sprintf("mount %T", m)
		label := "Mount"
		if named, ok := m.(interface{ Name() string }); ok && named.Name() != "" {
			label = strings.ToUpper(named.Name())
		}
		if err := s.mountHandler(at, label, path, h); err != nil {
			errs = append(errs, err)
			continue
		}
		if d, ok := m.(channel.HTTPDrainer); ok {
			s.drainers = append(s.drainers, d)
		}
	}
	var vals [maxFastParams]string
	for idx, root := range s.paramRoutes {
		if root == nil {
			s.paramMountOverlap[idx] = false
			continue
		}
		overlap := len(s.mountSubtrees) > 0
		if !overlap {
			for p := range s.mountExact {
				if p != "" && p[0] == '/' {
					if ep, _ := root.match(p, &vals); ep != nil {
						overlap = true
						break
					}
				}
			}
		}
		s.paramMountOverlap[idx] = overlap
	}
	return errors.Join(errs...)
}

func (s *Server) dropStaticRoutes(mountPath string) {
	trimmed := strings.TrimSuffix(mountPath, "/")
	prefix, _, hasWild := strings.Cut(mountPath, "{")
	isSubtree := strings.HasSuffix(mountPath, "/")
	for i := range s.staticRoutes {
		m := s.staticRoutes[i]
		if len(m) == 0 {
			continue
		}
		delete(m, mountPath)
		if isSubtree {
			delete(m, trimmed)
		}
		if isSubtree || hasWild {
			p := mountPath
			if hasWild {
				p = prefix
			}
			for k := range m {
				if strings.HasPrefix(k, p) {
					delete(m, k)
				}
			}
		}
	}
}

// track counts running requests, middleware included, so Serve can tell what is left.
func (s *Server) track(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := (uintptr(unsafe.Pointer(r)) >> 6) & 63 //nolint:gosec // G103: hashes request pointer to shard in-flight counters without allocation
		s.inFlight[idx].v.Add(1)
		defer s.inFlight[idx].v.Add(-1)
		next.ServeHTTP(w, r)
	})
}

func (s *Server) inFlightCount() int64 {
	var total int64
	for i := range s.inFlight {
		total += s.inFlight[i].v.Load()
	}
	return total
}

// Serve runs until ctx ends. Then it takes no new requests, tells mounted channels that hold
// connections (such as ws) to drain, and waits for the running ones; the ones left after
// ShutdownTimeout see their context canceled.
func (s *Server) Serve(_ channel.Key, ctx context.Context) error {
	if s.handler == nil {
		return errors.New("web: Serve before Build")
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.cfg.Addr)
	if err != nil {
		return err
	}
	boundAddr := ln.Addr().String()
	if s.cfg.OnReady != nil {
		s.cfg.OnReady(boundAddr)
	}
	if !s.cfg.DisableStartupMessage {
		out := s.cfg.StartupOutput
		if out == nil {
			out = os.Stderr
		}
		_, _ = io.WriteString(out, s.startupBanner(boundAddr, term.ColorEnabled(out)))
	}
	reqCtx, cancelReqs := context.WithCancel(context.WithoutCancel(ctx)) // keeps ctx values, such as a logger
	defer cancelReqs()
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: s.cfg.ReadHeaderTimeout,
		ReadTimeout:       s.cfg.ReadTimeout,
		WriteTimeout:      s.cfg.WriteTimeout,
		IdleTimeout:       s.cfg.IdleTimeout,
		MaxHeaderBytes:    s.cfg.MaxHeaderBytes,
		BaseContext:       func(net.Listener) context.Context { return reqCtx },
	}
	failed := make(chan error, 1)
	go func() {
		if s.cfg.DisableStartupMessage {
			slog.Info("listening", "addr", boundAddr)
		}
		failed <- srv.Serve(ln)
	}()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.ShutdownTimeout)
	defer cancel()
	for _, d := range s.drainers {
		d.DrainHTTP(channel.Key{})
	}
	shutdownErr := srv.Shutdown(grace)
	// Shutdown doesn't wait for hijacked connections; their handlers get the rest of the grace period.
	for shutdownErr == nil && s.inFlightCount() > 0 && grace.Err() == nil {
		time.Sleep(5 * time.Millisecond)
	}
	cancelReqs() // handlers that outlived the grace period learn it
	if shutdownErr != nil {
		_ = srv.Close()
	}
	// Poll the counter because a WaitGroup would race with requests starting on open connections.
	deadline := time.Now().Add(min(s.cfg.ShutdownTimeout/2, 2*time.Second))
	for s.inFlightCount() > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := s.inFlightCount(); n > 0 {
		return fmt.Errorf("%w: %d remaining", ErrShutdownTimeout, n)
	}
	return nil
}

type endpoint struct {
	cmd                   *core.Info
	view                  core.View
	out                   *core.Output
	raw                   http.Handler
	method, path, pattern string
	params                []param
	source                map[string]param
	body                  []core.Field
	bodySet               *core.FieldSet
	maxBody               int64
	status                int
	errStatus             map[string]int
	contentType           bool
	needsReq              bool
	singleErrCode         string
	singleErrStatus       int

	hasPath, hasQuery, hasBody, hasOutside bool
}

type param struct {
	core.Field
	from, name string
	pathIdx    int
}

func newEndpoint(cmd *core.Info, maxBody int64) (*endpoint, error) {
	view, ok := cmd.For("http")
	if !ok {
		return nil, errors.New("the command has no HTTP view")
	}
	method, path := cmd.Method("http"), cmd.Address("http")
	e := &endpoint{
		cmd: cmd, view: view, out: cmd.Output(), raw: cmd.RawHTTPHandler(channel.Key{}), maxBody: maxBody,
		method: method, path: path, pattern: routePattern(method, path),
	}
	pathPos := map[string]int{}
	for seg := range strings.SplitSeq(e.path, "/") {
		if name, _, ok := channel.PathParam(seg); ok {
			pathPos[name] = len(pathPos)
		}
	}
	var errs []error
	seen := map[[2]string]string{}
	for _, f := range view.Fields {
		if !f.Normal("http") {
			continue
		}
		from, name, _ := channel.Tag(f.Tag, "http")
		if name == "" {
			name = f.Name
		}
		idx, inPath := pathPos[name]
		switch {
		case from == "" && inPath:
			from = "path"
		case from == "" && slices.Contains([]string{"GET", "DELETE", "HEAD", "OPTIONS"}, e.method):
			from = "query"
		case from == "":
			from = "body"
		}
		switch from {
		case "body":
			e.body = append(e.body, f)
		case "path", "query":
			if from == "path" && !inPath {
				errs = append(errs, fmt.Errorf("%q comes from the path, but %s has no {%s}", f.Name, e.path, name))
				continue
			}
			if prev, dup := seen[[2]string{from, name}]; dup {
				errs = append(errs, fmt.Errorf("%q and %q both read the %s parameter %q", prev, f.Name, from, name))
				continue
			}
			seen[[2]string{from, name}] = f.Name
			if from == "query" {
				idx = -1
			}
			p := param{f, from, name, idx}
			e.params = append(e.params, p)
			e.hasPath = e.hasPath || from == "path"
			e.hasQuery = e.hasQuery || from == "query"
		}
	}
	if len(e.params) > 8 {
		e.source = make(map[string]param, len(e.params))
		for _, p := range e.params {
			e.source[p.Name] = p
		}
	}
	e.hasBody = len(e.body) > 0
	if e.raw != nil {
		for _, f := range e.body { // the handler must get the body unread
			errs = append(errs, fmt.Errorf(`raw Handler %s: middleware/resolver field %q would consume the request body; tag it http:"query" or http:"header"`, e.path, f.Name))
		}
	}
	if e.hasBody {
		e.bodySet = core.NewFieldSet(e.body)
	}
	e.hasOutside = slices.ContainsFunc(view.Outside, func(o core.Outside) bool { return o.Channel == "http" })
	e.needsReq = e.hasPath || e.hasQuery || e.hasBody || e.hasOutside
	switch len(view.Errors) {
	case 0:
	case 1:
		x := view.Errors[0]
		e.singleErrCode, e.singleErrStatus = x.Code, statusOf(x)
	default:
		e.errStatus = make(map[string]int, len(view.Errors))
		for _, x := range view.Errors {
			e.errStatus[x.Code] = statusOf(x)
		}
		if len(e.errStatus) == 1 {
			for code, status := range e.errStatus {
				e.singleErrCode, e.singleErrStatus = code, status
			}
			e.errStatus = nil
		}
	}
	if e.raw == nil {
		e.contentType = slices.ContainsFunc(e.out.Headers, isContentType)
		switch {
		case e.out.Statuses != nil:
			e.status = e.out.Statuses[0]
		case e.out.Result == nil:
			e.status = http.StatusNoContent
		default:
			e.status = http.StatusOK
		}
	}
	return e, errors.Join(errs...)
}

func (e *endpoint) findParam(field string) (param, bool) {
	if len(e.params) > 8 {
		p, ok := e.source[field]
		return p, ok
	}
	for _, p := range e.params {
		if p.Name == field {
			return p, true
		}
	}
	return param{}, false
}

type headerSink struct {
	mu    sync.Mutex
	state atomic.Int32 // 0=open and empty, 1=active, 2=closed
	hdrs  []channel.ResponseHeader
}

func (s *headerSink) WriteResponseHeader(name, value string, add bool) {
	if s.state.Load() == 2 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.CompareAndSwap(0, 1) || s.state.Load() == 1 {
		s.hdrs = append(s.hdrs, channel.ResponseHeader{Name: name, Value: value, Add: add})
	}
}

func (s *headerSink) snapshot() []channel.ResponseHeader {
	if s.state.Load() != 1 {
		return nil
	}
	s.mu.Lock()
	out := slices.Clone(s.hdrs)
	s.mu.Unlock()
	return out
}

func (s *headerSink) close() {
	if s.state.CompareAndSwap(0, 2) {
		return
	}
	s.mu.Lock()
	s.state.Store(2)
	s.hdrs = nil
	s.mu.Unlock()
}

type limitedBodyReader struct {
	r        io.Reader
	rem      int64
	overflow bool
}

func (l *limitedBodyReader) Read(p []byte) (int, error) {
	if l.overflow {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if int64(len(p))-1 > l.rem {
		p = p[:l.rem+1]
	}
	n, err := l.r.Read(p)
	if int64(n) > l.rem {
		l.rem = 0
		l.overflow = true
		return 0, io.EOF
	}
	l.rem -= int64(n)
	return n, err
}

type request struct {
	e             *endpoint
	w             http.ResponseWriter
	r             *http.Request
	query         map[string][]string
	rawQuery      string
	hasQuery      bool
	body          func(string) (channel.Raw, bool, error)
	bodyBuf       *bytes.Buffer
	rawBody       []byte
	rawBodyRead   bool
	bodyErr       error
	bodyRead      bool
	limitReader   limitedBodyReader
	paramVals     [maxFastParams]string
	paramCount    int
	hasFastParams bool

	readFn     func(string) (channel.Raw, bool, error)
	readBodyFn func() ([]byte, error)
	outsideFn  func(string, string) ([]string, bool)
}

var requestPool = sync.Pool{
	New: func() any {
		q := &request{}
		q.readFn = q.read
		q.readBodyFn = q.readRawBody
		q.outsideFn = q.outside
		return q
	},
}

func getRequest(e *endpoint, w http.ResponseWriter, r *http.Request) *request {
	q := requestPool.Get().(*request)
	q.e = e
	q.w = w
	q.r = r
	return q
}

func putRequest(q *request) {
	if q.bodyBuf != nil {
		putBuffer(q.bodyBuf)
		q.bodyBuf = nil
	}
	q.e = nil
	q.w = nil
	q.r = nil
	q.query = nil
	q.rawQuery = ""
	q.hasQuery = false
	q.body = nil
	q.rawBody = nil
	q.rawBodyRead = false
	q.bodyErr = nil
	q.bodyRead = false
	q.limitReader = limitedBodyReader{}
	clear(q.paramVals[:q.paramCount])
	q.paramCount = 0
	q.hasFastParams = false
	requestPool.Put(q)
}

func (q *request) channelRequestNoSink() channel.Request {
	var req channel.Request
	if q.e.hasPath || q.e.hasQuery || q.e.hasBody {
		req.Read = q.readFn
	}
	if q.e.hasBody && !q.e.hasPath && !q.e.hasQuery {
		req.ReadBody = q.readBodyFn
	}
	if q.e.hasOutside {
		req.Outside = q.outsideFn
	}
	return req
}

func applyResponseHeaders(w http.ResponseWriter, hdrs []channel.ResponseHeader) {
	for _, h := range hdrs {
		if h.Add {
			w.Header().Add(h.Name, h.Value)
		} else {
			w.Header().Set(h.Name, h.Value)
		}
	}
}

func (e *endpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if e.raw == nil {
		e.serveMatched(w, r, nil)
		return
	}
	r.Pattern = e.pattern
	q := getRequest(e, w, r)
	defer putRequest(q)
	// Do not pool headerSink so lingering goroutines cannot affect later requests.
	sink := &headerSink{}
	defer sink.close()
	req := q.channelRequestNoSink()
	req.ResponseHeaderSink = sink
	ran, applied := false, 0
	rw := &rawWriter{ResponseWriter: w}
	err := e.cmd.RunRaw(channel.Key{}, r.Context(), "http", req, func(ctx context.Context) {
		hdrs := sink.snapshot()
		applyResponseHeaders(w, hdrs)
		ran, applied = true, len(hdrs)
		e.raw.ServeHTTP(rw.wrap(), r.WithContext(ctx))
	})
	if err == nil || rw.wrote || rw.hijacked {
		return // once the handler has answered, the status can't change
	}
	if ran {
		w.Header().Del("Content-Length") // the handler's, for a body it never wrote
	}
	e.writeErrorWithHeaders(w, err, sink.snapshot()[applied:])
}

// serveMatched runs a typed endpoint with captures from the trie, if present.
func (e *endpoint) serveMatched(w http.ResponseWriter, r *http.Request, fastParams []string) {
	r.Pattern = e.pattern
	var req channel.Request
	if e.needsReq {
		q := getRequest(e, w, r)
		defer putRequest(q)
		q.paramCount = copy(q.paramVals[:], fastParams)
		q.hasFastParams = q.paramCount > 0
		req = q.channelRequestNoSink()
	}
	out, hdrs, err := e.cmd.RunWithHeaders(channel.Key{}, r.Context(), "http", req)
	if err == nil {
		err = e.reply(w, out, hdrs)
	}
	if err != nil {
		e.writeErrorWithHeaders(w, err, hdrs)
	}
}

func (q *request) outside(kind, name string) ([]string, bool) {
	switch kind {
	case "header":
		v := q.r.Header.Values(name)
		return v, len(v) > 0
	case "cookie":
		cookies := q.r.CookiesNamed(name)
		values := make([]string, len(cookies))
		for i, c := range cookies {
			values[i] = c.Value
		}
		return values, len(values) > 0
	}
	return nil, false
}

func scanSingleQuery(rawQuery, name string) (val string, found bool, ok bool) {
	n := len(rawQuery)
	if n == 0 {
		return "", false, true
	}
	count := 0
	for i := 0; i < n; {
		count++
		if count > 1000 {
			return "", false, false
		}
		start := i
		eq := -1
		valEsc := false
		for i < n {
			c := rawQuery[i]
			if c == '&' {
				break
			}
			switch c {
			case ';':
				return "", false, false
			case '=':
				if eq < 0 {
					eq = i
				}
			case '%', '+':
				if eq < 0 {
					return "", false, false
				}
				valEsc = true
			}
			i++
		}
		end := i
		if i < n {
			i++
		}
		if start == end {
			continue
		}
		var k, v string
		if eq >= 0 {
			k, v = rawQuery[start:eq], rawQuery[eq+1:end]
		} else {
			k = rawQuery[start:end]
		}
		if k == name {
			if found || valEsc {
				return "", false, false
			}
			val = v
			found = true
		}
	}
	return val, found, true
}

func (q *request) read(field string) (channel.Raw, bool, error) {
	if p, ok := q.e.findParam(field); ok {
		if p.from == "path" {
			if q.hasFastParams && p.pathIdx >= 0 && p.pathIdx < q.paramCount {
				return channel.Raw{Single: q.paramVals[p.pathIdx], HasSingle: true}, true, nil
			}
			return channel.Raw{Single: q.r.PathValue(p.name), HasSingle: true}, true, nil
		}
		if q.query == nil {
			if !q.hasQuery {
				if q.r.URL != nil {
					q.rawQuery = q.r.URL.RawQuery
				}
				q.hasQuery = true
			}
			if val, found, ok := scanSingleQuery(q.rawQuery, p.name); ok {
				if !found {
					return channel.Raw{}, false, nil
				}
				return channel.Raw{Single: val, HasSingle: true}, true, nil
			}
			q.query = q.r.URL.Query()
		}
		v, ok := q.query[p.name]
		return channel.Raw{Text: v}, ok, nil
	}
	if !q.bodyRead { // only now, so a 401 doesn't need it
		q.body, q.bodyErr = q.readBody()
		q.bodyRead = true
	}
	if q.bodyErr != nil {
		return channel.Raw{}, false, q.bodyErr
	}
	return q.body(field)
}

func (q *request) readRawBody() ([]byte, error) {
	if !q.rawBodyRead {
		q.rawBodyRead = true
		q.rawBody, q.bodyErr = q.loadBody()
	}
	return q.rawBody, q.bodyErr
}

const maxPooledBuffer = 256 << 10

func (q *request) loadBody() ([]byte, error) {
	// A missing type is refused too: browsers send cross-site bodies without one, no preflight.
	var ct string
	if v := q.r.Header["Content-Type"]; len(v) > 0 {
		ct = v[0]
	}
	if ct != "application/json" {
		if kind, _, _ := mime.ParseMediaType(ct); kind != "application/json" && !strings.HasSuffix(kind, "+json") {
			return nil, &httpError{http.StatusUnsupportedMediaType, "unsupported_body", "send JSON"}
		}
	}
	cl := q.r.ContentLength
	if cl > q.e.maxBody {
		var one [1]byte
		_, _ = http.MaxBytesReader(q.w, q.r.Body, 0).Read(one[:])
		return nil, &httpError{http.StatusRequestEntityTooLarge, "body_too_large", "the body is too large"}
	}
	var buf *bytes.Buffer
	if cl > maxPooledBuffer && cl <= int64(math.MaxInt-bytes.MinRead) {
		buf = bytes.NewBuffer(make([]byte, 0, int(cl)+bytes.MinRead))
	} else {
		buf = getBuffer()
		q.bodyBuf = buf
		if cl > 0 && cl <= maxPooledBuffer {
			if want := min(int(cl)+bytes.MinRead, maxPooledBuffer); buf.Cap() < want {
				buf.Grow(want)
			}
		}
	}
	q.limitReader = limitedBodyReader{r: q.r.Body, rem: q.e.maxBody}
	_, err := buf.ReadFrom(&q.limitReader)
	if q.limitReader.overflow {
		var one [1]byte
		_, _ = http.MaxBytesReader(q.w, q.r.Body, 0).Read(one[:])
		return nil, &httpError{http.StatusRequestEntityTooLarge, "body_too_large", "the body is too large"}
	}
	if err != nil {
		if _, large := errors.AsType[*http.MaxBytesError](err); large {
			return nil, &httpError{http.StatusRequestEntityTooLarge, "body_too_large", "the body is too large"}
		}
		return nil, &httpError{http.StatusBadRequest, "invalid_body", "the body can't be read"}
	}
	return buf.Bytes(), nil
}

func (q *request) readBody() (func(string) (channel.Raw, bool, error), error) {
	data, err := q.readRawBody()
	if err != nil {
		return nil, err
	}
	return core.ReadJSONSet(channel.Key{}, data, q.e.bodySet)
}

var (
	contentTypeJSON    = []string{"application/json"}[:1:1]
	contentTypeProblem = []string{"application/problem+json"}[:1:1]
	nosniffHeader      = []string{"nosniff"}[:1:1]
	trueJSON           = []byte("true")
	falseJSON          = []byte("false")
)

var bufPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}

func getBuffer() *bytes.Buffer {
	b := bufPool.Get().(*bytes.Buffer)
	b.Reset()
	return b
}

func putBuffer(b *bytes.Buffer) {
	if b.Cap() <= maxPooledBuffer {
		bufPool.Put(b)
	}
}

func isContentType(f core.Field) bool { return strings.EqualFold(f.Name, "Content-Type") }

func (e *endpoint) reply(w http.ResponseWriter, out any, hdrs []channel.ResponseHeader) error {
	info := e.out
	status := e.status
	if n := info.Status(out); n != 0 {
		status = n
	}
	if info.Statuses != nil && !slices.Contains(info.Statuses, status) {
		slog.Error("the status isn't in the tag of the output", "command", e.cmd.String(), "status", status)
		return core.Internal
	}
	var payload []byte
	raw, setJSONContentType := false, false
	if info.Result != nil && !noBody(status) {
		result := info.Of(out)
		if e.contentType {
			switch x := result.(type) {
			case []byte:
				payload, raw = x, true
			case string:
				payload, raw = []byte(x), true
			}
		}
		if !raw {
			switch b := result.(type) {
			case bool:
				if b {
					payload = trueJSON
				} else {
					payload = falseJSON
				}
				setJSONContentType = true
			case *bool:
				if b != nil {
					if *b {
						payload = trueJSON
					} else {
						payload = falseJSON
					}
					setJSONContentType = true
				}
			}
		}
		if !raw && !setJSONContentType {
			buf := getBuffer()
			defer putBuffer(buf)
			var err error
			if info.NoDuration {
				err = channel.MarshalJSONWritePlain(buf, result)
			} else {
				err = channel.MarshalJSONWrite(buf, result)
			}
			if err != nil { // before the status
				slog.Error("the output can't be JSON", "command", e.cmd.String(), "error", err)
				return core.Internal
			}
			payload, setJSONContentType = buf.Bytes(), true
		}
	}
	applyResponseHeaders(w, hdrs)
	if setJSONContentType {
		w.Header()["Content-Type"] = contentTypeJSON
	}
	for _, f := range info.Headers {
		writeHeader(w, f.Name, info.Value(out, f), f.Tag.Get("default"))
	}
	if raw {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	} else if len(payload) > 4096 && len(w.Header()["Content-Length"]) == 0 {
		w.Header()["Content-Length"] = []string{strconv.Itoa(len(payload))}
	}
	w.WriteHeader(status)
	if len(payload) > 0 {
		_, _ = w.Write(payload) //nolint:gosec // G705: writes JSON-encoded or command-defined response bytes with explicit Content-Type
	}
	return nil
}

var (
	stringerT = reflect.TypeFor[fmt.Stringer]()
	textT     = reflect.TypeFor[encoding.TextMarshaler]()
)

func noBody(status int) bool {
	return status == http.StatusNoContent || status == http.StatusResetContent || status == http.StatusNotModified
}

func writeHeader(w http.ResponseWriter, name string, v reflect.Value, def string) {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			if def != "" {
				w.Header().Set(name, def)
			}
			return
		}
		if v.Elem().Kind() == reflect.Slice { // *[]T writes each item, like []T
			v = v.Elem()
		}
	}
	switch x := v.Interface().(type) {
	case http.Cookie:
		setCookie(w, &x)
		return
	case *http.Cookie:
		setCookie(w, x)
		return
	case []http.Cookie:
		for i := range x {
			setCookie(w, &x[i])
		}
		return
	case []*http.Cookie:
		for _, c := range x {
			setCookie(w, c)
		}
		return
	}
	var texts []string
	switch {
	case v.Kind() == reflect.Slice:
		for i := range v.Len() {
			if s, ok := headerText(v.Index(i)); ok {
				texts = append(texts, s)
			}
		}
	case !v.IsZero():
		if s, ok := headerText(v); ok {
			texts = []string{s}
		}
	}
	if len(texts) == 0 && def != "" {
		texts = []string{def}
	}
	for _, t := range texts {
		if v.Kind() == reflect.Slice {
			w.Header().Add(name, t)
		} else {
			w.Header().Set(name, t)
		}
	}
}

func setCookie(w http.ResponseWriter, c *http.Cookie) {
	if c != nil && c.Name != "" {
		http.SetCookie(w, c)
	}
}

func headerText(v reflect.Value) (string, bool) {
	if v.Kind() == reflect.Pointer && v.IsNil() {
		return "", false
	}
	if s, ok := textOf(v.Interface()); ok {
		return s, true
	}
	if v.Kind() == reflect.Pointer {
		return headerText(v.Elem())
	}
	if pt := reflect.PointerTo(v.Type()); pt.Implements(stringerT) || pt.Implements(textT) {
		p := reflect.New(v.Type()) // the method belongs to the pointer
		p.Elem().Set(v)
		if s, ok := textOf(p.Interface()); ok {
			return s, true
		}
	}
	return fmt.Sprint(v.Interface()), true
}

func textOf(x any) (string, bool) {
	switch x := x.(type) {
	case fmt.Stringer:
		return x.String(), true
	case encoding.TextMarshaler:
		b, err := x.MarshalText()
		return string(b), err == nil
	}
	return "", false
}

var statuses = map[core.Category]int{
	core.CategoryInvalid:         http.StatusBadRequest,
	core.CategoryUnauthenticated: http.StatusUnauthorized,
	core.CategoryForbidden:       http.StatusForbidden,
	core.CategoryNotFound:        http.StatusNotFound,
	core.CategoryConflict:        http.StatusConflict,
	core.CategoryLimited:         http.StatusTooManyRequests,
	core.CategoryInternal:        http.StatusInternalServerError,
	core.CategoryUnavailable:     http.StatusServiceUnavailable,
	core.CategoryTimeout:         http.StatusGatewayTimeout,
}

func statusOf(e *core.Error) int {
	if kind, value, _ := channel.Tag(e.Tag, "http"); kind == "status" {
		if n, err := strconv.Atoi(value); err == nil {
			return n
		}
	}
	if n, ok := statuses[e.Category]; ok {
		return n
	}
	return http.StatusInternalServerError
}

type httpError struct {
	status        int
	code, message string
}

func (e *httpError) Error() string { return e.message }

func (e *endpoint) writeError(w http.ResponseWriter, err error) {
	e.writeErrorWithHeaders(w, err, nil)
}

func (e *endpoint) writeErrorWithHeaders(w http.ResponseWriter, err error, hdrs []channel.ResponseHeader) {
	status, code, detail := http.StatusInternalServerError, core.Internal.Code, core.Internal.Message
	var pub *core.Error
	switch x := err.(type) {
	case *httpError:
		if x != nil {
			status, code, detail = x.status, x.code, x.message
		}
	case *core.Error:
		pub = x
	default:
		if x, ok := errors.AsType[*httpError](err); ok && x != nil {
			status, code, detail = x.status, x.code, x.message
		} else if p, ok := errors.AsType[*core.Error](err); ok {
			pub = p
		}
	}
	if pub != nil {
		code, detail = pub.Code, pub.Message
		var known bool
		if pub.Data != nil {
			if e.singleErrStatus != 0 && code == e.singleErrCode {
				status, known = e.singleErrStatus, true
			} else if e.errStatus != nil {
				status, known = e.errStatus[code]
			}
		}
		if !known {
			status = statusOf(pub)
		}
	}
	buf := getBuffer()
	defer putBuffer(buf)
	if err := encodeProblem(buf, status, code, detail, pub, true); err != nil {
		buf.Reset()
		if err := encodeProblem(buf, status, code, detail, pub, false); err != nil {
			slog.Error("the error can't be JSON", "command", e.cmd.String(), "error", err)
			buf.Reset()
			_ = encodeProblem(buf, http.StatusInternalServerError, core.Internal.Code, core.Internal.Message, nil, false)
			status, pub = http.StatusInternalServerError, nil
		}
	}
	applyResponseHeaders(w, hdrs)
	if pub != nil {
		for _, f := range pub.Headers() {
			writeHeader(w, f.Name, pub.Value(f), f.Tag.Get("default"))
		}
	}
	w.Header()["Content-Type"] = contentTypeProblem
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

var (
	problemEncOpt = jsontext.AllowDuplicateNames(true)
	encPool       = sync.Pool{New: func() any { return jsontext.NewEncoder(io.Discard, problemEncOpt) }}
)

func writeProblemField(enc *jsontext.Encoder, name string, value jsontext.Token) error {
	if err := enc.WriteToken(jsontext.String(name)); err != nil {
		return err
	}
	return enc.WriteToken(value)
}

func encodeProblemFast(buf *bytes.Buffer, status int, code, detail string, pub *core.Error, data bool) bool {
	if pub != nil && len(pub.Fields) > 0 {
		return false
	}
	var numBuf [24]byte
	buf.WriteString(`{"title":`)
	channel.AppendJSONString(buf, http.StatusText(status))
	buf.WriteString(`,"status":`)
	buf.Write(strconv.AppendInt(numBuf[:0], int64(status), 10))
	buf.WriteString(`,"code":`)
	channel.AppendJSONString(buf, code)
	buf.WriteString(`,"detail":`)
	channel.AppendJSONString(buf, detail)
	if pub != nil && data {
		if !pub.WriteBodyFast(channel.Key{}, buf) {
			return false
		}
	}
	buf.WriteString("}\n")
	return true
}

func encodeProblem(buf *bytes.Buffer, status int, code, detail string, pub *core.Error, data bool) error {
	if encodeProblemFast(buf, status, code, detail, pub, data) {
		return nil
	}
	buf.Reset()
	enc := encPool.Get().(*jsontext.Encoder)
	enc.Reset(buf, problemEncOpt)
	defer func() {
		enc.Reset(io.Discard)
		encPool.Put(enc)
	}()

	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	if err := writeProblemField(enc, "title", jsontext.String(http.StatusText(status))); err != nil {
		return err
	}
	if err := writeProblemField(enc, "status", jsontext.Int(int64(status))); err != nil {
		return err
	}
	if err := writeProblemField(enc, "code", jsontext.String(code)); err != nil {
		return err
	}
	if err := writeProblemField(enc, "detail", jsontext.String(detail)); err != nil {
		return err
	}
	if pub != nil && len(pub.Fields) > 0 {
		if err := enc.WriteToken(jsontext.String("errors")); err != nil {
			return err
		}
		if err := channel.MarshalJSONEncode(enc, pub.Fields); err != nil {
			return err
		}
	}
	if pub != nil && data {
		if err := pub.WriteBody(enc); err != nil {
			return err
		}
	}
	return enc.WriteToken(jsontext.EndObject)
}

// rawWriter records whether a raw Handler answered, so a later failure knows whether it may still write.
type rawWriter struct {
	http.ResponseWriter
	wrote, hijacked bool
}

func (w *rawWriter) WriteHeader(code int) {
	w.wrote = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *rawWriter) Write(b []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the other methods of the real writer.
func (w *rawWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *rawWriter) flush() {
	w.wrote = true
	w.ResponseWriter.(http.Flusher).Flush()
}

func (w *rawWriter) hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := w.ResponseWriter.(http.Hijacker).Hijack()
	w.hijacked = w.hijacked || err == nil
	return conn, rw, err
}

type (
	rawFlusher       struct{ *rawWriter }
	rawHijacker      struct{ *rawWriter }
	rawFlushHijacker struct{ *rawWriter }
)

func (w rawFlusher) Flush()                                             { w.flush() }
func (w rawHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error)      { return w.hijack() }
func (w rawFlushHijacker) Flush()                                       { w.flush() }
func (w rawFlushHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) { return w.hijack() }

// wrap claims Flusher and Hijacker only when the real writer has them, so type checks stay true.
func (w *rawWriter) wrap() http.ResponseWriter {
	_, f := w.ResponseWriter.(http.Flusher)
	_, h := w.ResponseWriter.(http.Hijacker)
	switch {
	case f && h:
		return rawFlushHijacker{w}
	case f:
		return rawFlusher{w}
	case h:
		return rawHijacker{w}
	}
	return w
}

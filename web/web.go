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
	"mime"
	"net"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/origo-go/origo/core"
	"github.com/origo-go/origo/internal/channel"
	"github.com/origo-go/origo/internal/term"
)

// ErrShutdownTimeout is returned by Serve when handlers are still running after
// the shutdown grace period, even after their request contexts were canceled.
var ErrShutdownTimeout = errors.New("web: shutdown timed out with requests still in flight")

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

// Server is the HTTP channel. Pass it to core.New.
type Server struct {
	cfg          Config
	attached     atomic.Bool
	mux          *http.ServeMux
	handler      http.Handler
	spec         []byte
	paths        map[string]string
	inFlight     atomic.Int64
	routeCount   int
	openAPIRoute string
	docsRoute    string
	mounts       []mountedRoute
	drainers     []channel.HTTPDrainer
	channels     []string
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

var position = regexp.MustCompile(` \(registered at [^)]*\)`)

// handle registers a route. net/http panics on conflicting patterns: report them instead.
func (s *Server) handle(at, pattern string, h http.Handler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s: %s: %s", at, pattern, position.ReplaceAllString(fmt.Sprint(r), ""))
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
	for _, cmd := range b.Commands {
		e, err := newEndpoint(cmd, s.cfg.MaxBodyBytes)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", cmd.At, err))
			continue
		}
		if e.raw == nil {
			endpoints = append(endpoints, e)
		}
		if err := s.registerRoute(cmd.At, routePattern(e.method, e.path), e.path, e); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	s.routeCount = len(b.Commands)
	spec, err := s.document(b, endpoints)
	if err != nil {
		return err
	}
	s.spec = spec
	if p := s.cfg.OpenAPIPath; !s.cfg.DisableOpenAPI && p != "-" {
		if err := s.checkExclusivePath(p, "web: OpenAPIPath"); err != nil {
			return err
		}
		h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(s.spec)
		})
		if err := s.registerRoute("OpenAPI", routePattern("GET", p), p, h); err != nil {
			return err
		}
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

// route serves the mux, but answers the mux's own 404 and 405 as problem+json.
// Matched routes, raw Handlers and mounted channels are served untouched.
// Matches twice per request (Handler, then ServeHTTP); ~100ns overhead, profile before adding caching.
func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	if r.RequestURI != "*" {
		if h, pattern := s.mux.Handler(r); pattern == "" {
			unrouted(w, r, h)
			return
		}
	}
	s.mux.ServeHTTP(w, r)
}

// unrouted runs the mux's fallback, which may also be a redirect to a cleaned path, and rewrites 404/405.
func unrouted(w http.ResponseWriter, r *http.Request, h http.Handler) {
	rec := &fallbackWriter{header: http.Header{}}
	h.ServeHTTP(rec, r)
	var code, detail string
	switch rec.code {
	case http.StatusNotFound:
		code, detail = "not_found", "no route matches the request"
	case http.StatusMethodNotAllowed:
		code, detail = "method_not_allowed", "the method is not allowed for this path"
		w.Header().Set("Allow", rec.header.Get("Allow"))
	default:
		maps.Copy(w.Header(), rec.header)
		w.WriteHeader(rec.code)
		_, _ = w.Write(rec.body.Bytes())
		return
	}
	buf := getBuffer()
	defer putBuffer(buf)
	_ = encodeProblem(buf, rec.code, code, detail, nil, false)
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(rec.code)
	if r.Method != http.MethodHead {
		_, _ = w.Write(buf.Bytes())
	}
}

type fallbackWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (w *fallbackWriter) Header() http.Header { return w.header }

func (w *fallbackWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}

func (w *fallbackWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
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
	if prev, taken := s.paths[path]; taken {
		return fmt.Errorf("%s %q is already used at %s", label, path, prev)
	}
	return nil
}

func (s *Server) registerRoute(at, pattern, path string, h http.Handler) error {
	if err := s.handle(at, pattern, h); err != nil {
		return err
	}
	if _, taken := s.paths[path]; !taken {
		s.paths[path] = at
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
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		docs.ServeHTTP(w, r)
	})
	if err := s.registerRoute("OpenAPI Docs", routePattern("GET", docsPath), docsPath, h); err != nil {
		return err
	}
	s.docsRoute = docsPath
	return nil
}

// Mount adds the handlers of other channels, such as MCP, after every Attach.
func (s *Server) Mount(_ channel.Key, mounters []channel.HTTPMounter) error {
	if s.mux == nil {
		return errors.New("web: Mount before Attach")
	}
	var errs []error
	for _, m := range mounters {
		path, h := m.MountHTTP(channel.Key{})
		if path == "" || h == nil {
			continue
		}
		at := fmt.Sprintf("mount %T", m)
		if err := s.checkExclusivePath(path, at+": path"); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := s.registerRoute(at, path, path, h); err != nil {
			errs = append(errs, err)
			continue
		}
		label := "Mount"
		if named, ok := m.(interface{ Name() string }); ok && named.Name() != "" {
			label = strings.ToUpper(named.Name())
		}
		s.mounts = append(s.mounts, mountedRoute{label: label, path: path})
		if d, ok := m.(channel.HTTPDrainer); ok {
			s.drainers = append(s.drainers, d)
		}
	}
	return errors.Join(errs...)
}

// track counts running requests, middleware included, so Serve can tell what is left.
func (s *Server) track(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.inFlight.Add(1)
		defer s.inFlight.Add(-1)
		next.ServeHTTP(w, r)
	})
}

// Serve runs until ctx ends. Then it takes no new requests, tells mounted channels that hold
// connections (such as ws) to drain, and waits for the running ones; the ones left after
// ShutdownTimeout see their context canceled.
func (s *Server) Serve(_ channel.Key, ctx context.Context) error {
	if s.handler == nil {
		return errors.New("web: Serve before Build")
	}
	ln, err := net.Listen("tcp", s.cfg.Addr)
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
	for shutdownErr == nil && s.inFlight.Load() > 0 && grace.Err() == nil {
		time.Sleep(5 * time.Millisecond)
	}
	cancelReqs() // handlers that outlived the grace period learn it
	if shutdownErr != nil {
		_ = srv.Close()
	}
	// Poll the counter because a WaitGroup would race with requests starting on open connections.
	deadline := time.Now().Add(min(s.cfg.ShutdownTimeout/2, 2*time.Second))
	for s.inFlight.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := s.inFlight.Load(); n > 0 {
		return fmt.Errorf("%w: %d remaining", ErrShutdownTimeout, n)
	}
	return nil
}

type endpoint struct {
	cmd          *core.Info
	view         core.View
	out          *core.Output
	raw          http.Handler
	method, path string
	params       []param
	source       map[string]param
	body         []core.Field
	bodySet      *core.FieldSet
	maxBody      int64
	status       int
	errStatus    map[string]int
	contentType  bool

	hasPath, hasQuery, hasBody, hasOutside bool
}

type param struct {
	core.Field
	from, name string
}

func newEndpoint(cmd *core.Info, maxBody int64) (*endpoint, error) {
	view, ok := cmd.For("http")
	if !ok {
		return nil, errors.New("the command has no HTTP view")
	}
	e := &endpoint{
		cmd: cmd, view: view, out: cmd.Output(), raw: cmd.RawHTTPHandler(channel.Key{}), maxBody: maxBody,
		method: cmd.Method("http"), path: cmd.Address("http"),
		source: map[string]param{}, errStatus: map[string]int{},
	}
	inPath := map[string]bool{}
	for seg := range strings.SplitSeq(e.path, "/") {
		if name, _, ok := channel.PathParam(seg); ok {
			inPath[name] = true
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
		switch {
		case from == "" && inPath[name]:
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
			if from == "path" && !inPath[name] {
				errs = append(errs, fmt.Errorf("%q comes from the path, but %s has no {%s}", f.Name, e.path, name))
				continue
			}
			if prev, dup := seen[[2]string{from, name}]; dup {
				errs = append(errs, fmt.Errorf("%q and %q both read the %s parameter %q", prev, f.Name, from, name))
				continue
			}
			seen[[2]string{from, name}] = f.Name
			p := param{f, from, name}
			e.params = append(e.params, p)
			e.source[f.Name] = p
			e.hasPath = e.hasPath || from == "path"
			e.hasQuery = e.hasQuery || from == "query"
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
	for _, x := range view.Errors {
		e.errStatus[x.Code] = statusOf(x)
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

type respHeader struct {
	name, value string
	add         bool
}

type request struct {
	e           *endpoint
	w           http.ResponseWriter
	r           *http.Request
	query       map[string][]string
	body        func(string) (channel.Raw, bool, error)
	bodyErr     error
	bodyRead    bool
	mu          sync.Mutex
	respHeaders []respHeader
}

func (q *request) channelRequest() channel.Request {
	req := channel.Request{ResponseHeader: q.recordResponseHeader}
	if q.e.hasPath || q.e.hasQuery || q.e.hasBody {
		req.Read = q.read
	}
	if q.e.hasOutside {
		req.Outside = q.outside
	}
	return req
}

func (q *request) recordResponseHeader(name, value string, add bool) {
	q.mu.Lock()
	q.respHeaders = append(q.respHeaders, respHeader{name: name, value: value, add: add})
	q.mu.Unlock()
}

func (q *request) snapshotResponseHeaders() []respHeader {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.respHeaders)
}

func applyResponseHeaders(w http.ResponseWriter, hdrs []respHeader) {
	for _, h := range hdrs {
		if h.add {
			w.Header().Add(h.name, h.value)
		} else {
			w.Header().Set(h.name, h.value)
		}
	}
}

func (e *endpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := &request{e: e, w: w, r: r}
	req := q.channelRequest()
	if e.raw != nil {
		ran, applied := false, 0
		rw := &rawWriter{ResponseWriter: w}
		err := e.cmd.RunRaw(channel.Key{}, r.Context(), "http", req, func(ctx context.Context) {
			hdrs := q.snapshotResponseHeaders()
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
		e.writeErrorWithHeaders(w, err, q.snapshotResponseHeaders()[applied:])
		return
	}
	out, err := e.cmd.Run(channel.Key{}, r.Context(), "http", req)
	if err == nil {
		err = e.reply(w, out, q.snapshotResponseHeaders())
	}
	if err != nil {
		e.writeErrorWithHeaders(w, err, q.snapshotResponseHeaders())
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

func (q *request) read(field string) (channel.Raw, bool, error) {
	if p, ok := q.e.source[field]; ok {
		if p.from == "path" {
			return channel.Raw{Text: []string{q.r.PathValue(p.name)}}, true, nil
		}
		if q.query == nil {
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

func (q *request) readBody() (func(string) (channel.Raw, bool, error), error) {
	// A missing type is refused too: browsers send cross-site bodies without one, no preflight.
	if kind, _, _ := mime.ParseMediaType(q.r.Header.Get("Content-Type")); kind != "application/json" && !strings.HasSuffix(kind, "+json") {
		return nil, &httpError{http.StatusUnsupportedMediaType, "unsupported_body", "send JSON"}
	}
	data, err := io.ReadAll(http.MaxBytesReader(q.w, q.r.Body, q.e.maxBody))
	if _, large := errors.AsType[*http.MaxBytesError](err); large {
		return nil, &httpError{http.StatusRequestEntityTooLarge, "body_too_large", "the body is too large"}
	}
	if err != nil {
		return nil, &httpError{http.StatusBadRequest, "invalid_body", "the body can't be read"}
	}
	return core.ReadJSONSet(channel.Key{}, data, q.e.bodySet)
}

var bufPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}

func getBuffer() *bytes.Buffer {
	b := bufPool.Get().(*bytes.Buffer)
	b.Reset()
	return b
}

func putBuffer(b *bytes.Buffer) {
	if b.Cap() <= 64<<10 {
		bufPool.Put(b)
	}
}

func isContentType(f core.Field) bool { return strings.EqualFold(f.Name, "Content-Type") }

func (e *endpoint) reply(w http.ResponseWriter, out any, hdrs []respHeader) error {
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
			buf := getBuffer()
			defer putBuffer(buf)
			if err := channel.MarshalJSONWrite(buf, result); err != nil { // before the status
				slog.Error("the output can't be JSON", "command", e.cmd.String(), "error", err)
				return core.Internal
			}
			payload, setJSONContentType = buf.Bytes(), true
		}
	}
	applyResponseHeaders(w, hdrs)
	if setJSONContentType {
		w.Header().Set("Content-Type", "application/json")
	}
	for _, f := range info.Headers {
		writeHeader(w, f.Name, info.Value(out, f), f.Tag.Get("default"))
	}
	if raw {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	}
	w.WriteHeader(status)
	if len(payload) > 0 {
		_, _ = w.Write(payload)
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

func (e *endpoint) writeErrorWithHeaders(w http.ResponseWriter, err error, hdrs []respHeader) {
	status, code, detail := http.StatusInternalServerError, core.Internal.Code, core.Internal.Message
	var pub *core.Error
	if x, ok := errors.AsType[*httpError](err); ok {
		status, code, detail = x.status, x.code, x.message
	} else if p, ok := errors.AsType[*core.Error](err); ok && p != nil {
		pub, code, detail = p, p.Code, p.Message
		var known bool
		if p.Data != nil {
			status, known = e.errStatus[code]
		}
		if !known {
			status = statusOf(p)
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
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

var encPool = sync.Pool{New: func() any { return jsontext.NewEncoder(io.Discard) }}

func writeProblemField(enc *jsontext.Encoder, name string, value jsontext.Token) error {
	if err := enc.WriteToken(jsontext.String(name)); err != nil {
		return err
	}
	return enc.WriteToken(value)
}

func encodeProblem(buf *bytes.Buffer, status int, code, detail string, pub *core.Error, data bool) error {
	enc := encPool.Get().(*jsontext.Encoder)
	enc.Reset(buf)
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

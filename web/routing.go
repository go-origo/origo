package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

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
func handle(mux *http.ServeMux, at, pattern string, h http.Handler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s: %s: %s", at, pattern, stripRegisteredAt(fmt.Sprint(r)))
		}
	}()
	mux.Handle(pattern, h)
	return nil
}

// Attach plans every command. The core calls it once during Build.
func (s *Server) Attach(_ channel.Key, b *core.Built) error {
	cors, err := newCORS(s.cfg.CORS)
	if err := errors.Join(s.cfg.validate(), err); err != nil {
		return err
	}
	if !s.attached.CompareAndSwap(false, true) {
		return errors.New("web: this Server is already attached to an app; call web.New for each app")
	}
	s.mux = http.NewServeMux()
	s.appContext = func(ctx context.Context) context.Context {
		ctx = b.AppContext(channel.Key{}, ctx)
		if s.mcpPattern != "" {
			ctx = context.WithValue(ctx, channel.MCPMatchKey{}, s.matchesMCP)
		}
		return ctx
	}
	s.paramMountOverlap = [7]bool{}
	s.mountExact = nil
	s.mountSubtrees = nil
	s.moduleMux = nil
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
	registered := map[[2]string]string{} // the place of each method and path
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
		registered[[2]string{e.method, e.path}] = cmd.At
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
			if _, ok := registered[[2]string{http.MethodHead, e.path}]; !ok {
				s.addParamRoute(headIdx, e)
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if s.cfg.Health != "" {
		for _, method := range []string{http.MethodGet, http.MethodHead, ""} {
			if at, taken := registered[[2]string{method, s.cfg.Health}]; taken {
				return fmt.Errorf("web: Health %q is already used at %s", s.cfg.Health, at)
			}
		}
		s.paths[s.cfg.Health] = "web: Health"
	}
	s.routeCount = len(b.Commands)
	apiPath := s.openAPIPath()
	if apiPath != "" || s.cfg.Docs != nil {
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
	if apiPath != "" {
		p := apiPath
		if err := s.checkExclusivePath(p, "web: OpenAPIPath"); err != nil {
			return err
		}
		pattern := routePattern(http.MethodGet, p)
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Pattern = pattern
			w.Header()["Content-Type"] = contentTypeJSON
			w.Header()["X-Content-Type-Options"] = nosniffHeader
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
	observed := b.Observed(channel.Key{})
	var h http.Handler = http.HandlerFunc(s.route)
	if observed && len(s.cfg.Middleware) > 0 {
		h = s.renameRequest(h)
	}
	for _, mw := range slices.Backward(s.cfg.Middleware) { // [0] ends up outermost
		if mw != nil {
			h = mw(h)
		}
	}
	if len(s.cfg.Middleware) > 0 && !observed {
		h = s.inApp(h)
	}
	if s.cfg.CrossOrigin != nil {
		h = s.cfg.CrossOrigin.Handler(h)
	}
	if !s.cfg.DisableCORS {
		cors.next = h
		h = cors
	}
	if observed {
		h = s.inApp(s.observe(h))
	}
	if s.cfg.Health != "" {
		h = health(s.cfg.Health, h)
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
	mux := s.mux
	if s.moduleMux != nil && s.takenByModule(r) {
		mux = s.moduleMux
	}
	pw := getProbeWriter(w)
	defer putProbeWriter(pw)
	mux.ServeHTTP(pw, r)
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

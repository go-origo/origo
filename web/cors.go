package web

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

// CORSConfig says which pages on other origins may call the app from a browser. The
// zero value lets every origin call the paths under /api/ with any of the usual
// methods and any request header, without cookies:
//
//	CORS: web.CORSConfig{
//		AllowedOrigins:   []string{"https://app.example.com"},
//		AllowCredentials: true,
//	},
//
// CORS only decides what a browser lets those pages do. It is no access control: it
// refuses no request, and other clients ignore it.
type CORSConfig struct {
	// Paths are the paths other origins may call, where * stands for any text, slashes
	// included, and the slashes around the path don't count: "api/*" (the default) is
	// everything under /api/, but not /api itself.
	Paths []string
	// AllowedOrigins are the origins that may call them, such as
	// "https://app.example.com". An entry may have one *, as in "https://*.example.com".
	// Every origin may when this and AllowedOriginPatterns are empty, or with "*".
	AllowedOrigins []string
	// AllowedOriginPatterns allow further origins, such as preview deployments. A
	// pattern may match any part of the origin, so start it with ^ and end it with $:
	//
	//	regexp.MustCompile(`^https://pr-\d+\.preview\.example\.com$`)
	AllowedOriginPatterns []*regexp.Regexp
	// AllowedMethods are the methods other origins may use. Empty means GET, HEAD, POST,
	// PUT, PATCH, DELETE and OPTIONS.
	AllowedMethods []string
	// AllowedHeaders are the request headers other origins may send. Empty, or "*",
	// means every header.
	AllowedHeaders []string
	// ExposedHeaders are the response headers their scripts may read, besides the few a
	// browser always shows.
	ExposedHeaders []string
	// MaxAge is how long a browser may remember the answer to a preflight request, in
	// whole seconds. Zero leaves it to the browser.
	MaxAge time.Duration
	// AllowCredentials lets their requests carry cookies. List the origins you trust
	// too: without AllowedOrigins or AllowedOriginPatterns, any site can call the app as
	// the visitor who is logged in. deploy:check warns about it.
	AllowCredentials bool
}

var (
	corsPaths   = []string{"api/*"}
	corsMethods = []string{
		http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions,
	}

	everyOrigin = []string{"*"}[:1:1]
	trueHeader  = []string{"true"}[:1:1]
	varyOrigin  = []string{"Origin"}[:1:1]
)

const varyPreflight = "Origin, Access-Control-Request-Method, Access-Control-Request-Headers"

// cors is a CORSConfig prepared for requests.
type cors struct {
	next            http.Handler
	paths           [][]string // split at each *
	escaped         bool       // a path has a %, so it may name an encoded slash
	every           bool       // every origin is allowed
	origins         [][]string // lower case, split at the *
	patterns        []*regexp.Regexp
	methods         []string
	headers         []string // lower case; nil allows every header
	exposed, maxAge []string // the header values; nil sends none
	credentials     bool
}

// newCORS prepares c, or fails for a value that could never have an effect.
func newCORS(c CORSConfig) (*cors, error) {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf("web: CORS."+format, args...)) }

	x := &cors{credentials: c.AllowCredentials, patterns: slices.Clone(c.AllowedOriginPatterns), methods: corsMethods}
	paths := c.Paths
	if len(paths) == 0 {
		paths = corsPaths
	}
	for i, p := range paths {
		switch {
		case p == "" || strings.ContainsAny(p, " ?#{}") || strings.Contains(p, "://"):
			fail("Paths[%d] %q must be a path such as api/*, where * is any text", i, p)
		case strings.Contains(pathEscapes.Replace(p), "%"):
			fail("Paths[%d] %q may only have the escapes %%2F, a slash inside a segment, and %%25, a percent sign; write other characters as they are", i, p)
		}
		x.paths = append(x.paths, strings.Split(strings.Trim(p, "/"), "*"))
		x.escaped = x.escaped || strings.Contains(p, "%")
	}

	x.every = len(c.AllowedOrigins)+len(c.AllowedOriginPatterns) == 0 || slices.Contains(c.AllowedOrigins, "*")
	for i, o := range c.AllowedOrigins {
		if problem := originProblem(o); problem != "" {
			fail("AllowedOrigins[%d] %q %s", i, o, problem)
		}
		x.origins = append(x.origins, strings.Split(strings.ToLower(o), "*"))
	}
	for i, p := range c.AllowedOriginPatterns {
		if p == nil {
			fail("AllowedOriginPatterns[%d] is nil", i)
		}
	}

	for i, m := range c.AllowedMethods {
		if !isToken(m) || m == "*" || m != strings.ToUpper(m) {
			fail("AllowedMethods[%d] %q must be a method in upper case, such as GET; leave the list empty to allow every method", i, m)
		}
	}
	if len(c.AllowedMethods) > 0 {
		x.methods = slices.Clone(c.AllowedMethods)
	}
	for i, h := range c.AllowedHeaders {
		if !isToken(h) {
			fail("AllowedHeaders[%d] %q must be a header name, or *", i, h)
		}
		x.headers = append(x.headers, strings.ToLower(h))
	}
	if slices.Contains(x.headers, "*") {
		x.headers = nil
	}
	exposed := make([]string, len(c.ExposedHeaders))
	for i, h := range c.ExposedHeaders {
		switch {
		case !isToken(h):
			fail("ExposedHeaders[%d] %q must be a header name", i, h)
		case h == "*" && c.AllowCredentials:
			fail("ExposedHeaders[%d]: a browser takes * for the name of a header with AllowCredentials; list the headers", i)
		}
		exposed[i] = http.CanonicalHeaderKey(h)
	}
	if len(exposed) > 0 {
		x.exposed = []string{strings.Join(exposed, ", ")}[:1:1]
	}
	switch {
	case c.MaxAge < 0:
		fail("MaxAge must be nonnegative")
	case c.MaxAge > 0 && c.MaxAge < time.Second:
		fail("MaxAge must be at least a second, got %v", c.MaxAge)
	case c.MaxAge > 0:
		x.maxAge = []string{strconv.FormatInt(int64(c.MaxAge/time.Second), 10)}
	}
	return x, errors.Join(errs...)
}

// originProblem says why no browser sends an origin that matches o, or returns "".
func originProblem(o string) string {
	o = strings.ToLower(o) // as it is compared
	if o == "*" || o == "null" {
		return ""
	}
	if strings.Count(o, "*") > 1 {
		return "may have only one *"
	}
	scheme, host, ok := strings.Cut(o, "://")
	if !ok {
		host, ok = strings.CutPrefix(o, "*")
	}
	switch {
	case !ok || host == "" || strings.HasPrefix(o, "://"):
		return "must be an origin such as https://app.example.com"
	case strings.ContainsAny(o, " ,"):
		return "must be a single origin, without spaces"
	case strings.ContainsFunc(o, func(r rune) bool { return r < ' ' || r > '~' }):
		return "must be plain ASCII, with an international domain in its xn-- form"
	case strings.ContainsAny(host, `/\?#@`):
		return "must end at the host or port, without a path"
	case scheme == "https" && strings.HasSuffix(o, ":443"), scheme == "http" && strings.HasSuffix(o, ":80"):
		return "must leave out the default port, as browsers do"
	case strings.Contains(o, "*"):
		return ""
	}
	u, err := url.Parse(o)
	if err != nil || u.Hostname() == "" {
		return "must be an origin such as https://app.example.com"
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if strings.HasSuffix(u.Host, ":") || u.Port() != "" && (err != nil || port == 0 || u.Port()[0] == '0') {
		return "must end with a port from 1 to 65535, or with the host"
	}
	return ""
}

func isToken(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && !strings.ContainsRune("!#$%&'*+-.^_`|~", r)
	})
}

// ServeHTTP answers a preflight request by itself, and adds the headers to every other
// response, unless the request is outside the paths or opens a WebSocket.
func (c *cors) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !c.covers(r.URL) || channel.IsWebSocketUpgrade(r) {
		c.next.ServeHTTP(w, r)
		return
	}
	if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
		c.preflight(w.Header(), r)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	cw := &corsWriter{ResponseWriter: w, cors: c}
	if c.allowsMethod(r.Method) {
		cw.origin = c.allowOrigin(r)
	}
	c.next.ServeHTTP(cw.wrap(), r)
	cw.addHeaders() // the server writes them for a handler that wrote nothing
}

// covers reports whether the path of u is one of the paths. As in routing, an encoded
// slash is part of its segment, so /api%2Fusers is not under /api/.
func (c *cors) covers(u *url.URL) bool {
	if !strings.Contains(u.Path, "%") && !strings.Contains(u.RawPath, "%2F") && !strings.Contains(u.RawPath, "%2f") {
		return c.matchesPath(u.Path)
	}
	if !c.mayMatch(u.Path) {
		return false
	}
	path, err := url.PathUnescape(keepSlashes.Replace(u.EscapedPath()))
	return err == nil && c.matchesPath(path)
}

var pathEscapes = strings.NewReplacer("%2F", "", "%25", "")

var keepSlashes = strings.NewReplacer("%25", "%2525", "%2F", "%252F", "%2f", "%252F")

// mayMatch spares the allocations of covers to an encoded path that can't match: one
// that, decoded, does not start like any of the paths.
func (c *cors) mayMatch(decoded string) bool {
	decoded = strings.TrimLeft(decoded, "/")
	return c.escaped || slices.ContainsFunc(c.paths, func(p []string) bool { return strings.HasPrefix(decoded, p[0]) })
}

func (c *cors) matchesPath(path string) bool {
	path = strings.Trim(path, "/")
	for _, p := range c.paths {
		if matchStars(p, path) {
			return true
		}
	}
	return false
}

// matchStars reports whether s is the pieces, in order, with any text between them.
func matchStars(pieces []string, s string) bool {
	last := len(pieces) - 1
	if last == 0 {
		return s == pieces[0]
	}
	s, ok := strings.CutPrefix(s, pieces[0])
	if !ok {
		return false
	}
	for _, p := range pieces[1:last] {
		i := strings.Index(s, p)
		if i < 0 {
			return false
		}
		s = s[i+len(p):]
	}
	return strings.HasSuffix(s, pieces[last])
}

func (c *cors) preflight(h http.Header, r *http.Request) {
	h.Add("Vary", varyPreflight)
	method, headers := r.Header["Access-Control-Request-Method"][:1:1], r.Header["Access-Control-Request-Headers"]
	origin := c.allowOrigin(r)
	if origin == nil || !c.allowsMethod(method[0]) || !c.allowsHeaders(headers) {
		return // without the headers, the browser doesn't send the request
	}
	h["Access-Control-Allow-Origin"] = origin
	h["Access-Control-Allow-Methods"] = method
	if len(headers) > 0 && headers[0] != "" {
		h["Access-Control-Allow-Headers"] = headers
	}
	if c.credentials {
		h["Access-Control-Allow-Credentials"] = trueHeader
	}
	if c.maxAge != nil {
		h["Access-Control-Max-Age"] = c.maxAge
	}
}

// allowOrigin returns the Access-Control-Allow-Origin of the response to r, or nil when
// r names no origin or one that is not allowed.
func (c *cors) allowOrigin(r *http.Request) []string {
	origin := r.Header["Origin"]
	switch {
	case len(origin) == 0 || origin[0] == "":
		return nil
	case c.every && !c.credentials:
		return everyOrigin
	case c.every || c.namesOrigin(origin[0]): // a browser refuses * with credentials
		return origin[:1:1]
	}
	return nil
}

func (c *cors) namesOrigin(origin string) bool {
	lower := strings.ToLower(origin)
	return slices.ContainsFunc(c.origins, func(o []string) bool { return matchStars(o, lower) }) ||
		slices.ContainsFunc(c.patterns, func(p *regexp.Regexp) bool { return p.MatchString(origin) })
}

func (c *cors) allowsMethod(method string) bool {
	return method == http.MethodOptions || slices.Contains(c.methods, method)
}

func (c *cors) allowsHeaders(lists []string) bool {
	if c.headers == nil {
		return true
	}
	for _, list := range lists {
		for name := range strings.SplitSeq(list, ",") {
			if name = strings.ToLower(strings.TrimSpace(name)); name != "" && !slices.Contains(c.headers, name) {
				return false
			}
		}
	}
	return true
}

// corsWriter adds the headers right before the response starts, so that those of the
// handler win and its Vary is kept.
type corsWriter struct {
	http.ResponseWriter
	cors   *cors
	origin []string // nil when the response allows no origin
	added  bool
}

func (w *corsWriter) addHeaders() {
	if w.added {
		return
	}
	w.added = true
	h := w.Header()
	if vary := h["Vary"]; len(vary) == 0 {
		h["Vary"] = varyOrigin
	} else {
		h["Vary"] = append([]string{"Origin"}, vary...)
	}
	if w.origin == nil {
		return
	}
	addHeader(h, "Access-Control-Allow-Origin", w.origin)
	addHeader(h, "Access-Control-Expose-Headers", w.cors.exposed)
	if w.cors.credentials {
		addHeader(h, "Access-Control-Allow-Credentials", trueHeader)
	}
}

func addHeader(h http.Header, name string, value []string) {
	if value != nil && h[name] == nil {
		h[name] = value
	}
}

func (w *corsWriter) WriteHeader(code int) {
	if code < 100 || code > 199 || code == http.StatusSwitchingProtocols { // the response starts after a 1xx
		w.addHeaders()
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *corsWriter) Write(p []byte) (int, error) {
	w.addHeaders()
	return w.ResponseWriter.Write(p)
}

// ReadFrom keeps the server's fast path for files.
func (w *corsWriter) ReadFrom(r io.Reader) (int64, error) {
	w.addHeaders()
	return io.Copy(w.ResponseWriter, r)
}

// FlushError is what http.ResponseController calls. Unwrap alone would skip addHeaders.
func (w *corsWriter) FlushError() error {
	w.addHeaders()
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Unwrap lets http.ResponseController reach the other methods of the real writer.
func (w *corsWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *corsWriter) hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.ResponseWriter.(http.Hijacker).Hijack()
}

type (
	corsFlusher       struct{ *corsWriter }
	corsHijacker      struct{ *corsWriter }
	corsFlushHijacker struct{ *corsWriter }
)

func (w corsFlusher) Flush()                                             { _ = w.FlushError() }
func (w corsHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error)      { return w.hijack() }
func (w corsFlushHijacker) Flush()                                       { _ = w.FlushError() }
func (w corsFlushHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) { return w.hijack() }

// wrap claims Flusher and Hijacker only when the real writer has them, so type checks stay true.
func (w *corsWriter) wrap() http.ResponseWriter {
	_, f := w.ResponseWriter.(http.Flusher)
	_, h := w.ResponseWriter.(http.Hijacker)
	switch {
	case f && h:
		return corsFlushHijacker{w}
	case f:
		return corsFlusher{w}
	case h:
		return corsHijacker{w}
	}
	return w
}

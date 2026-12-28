// Package middleware provides optional, zero-dependency net/http middlewares
// compatible with web.Config.Middleware and standard http.Handler stacks.
package middleware

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/textproto"
	"slices"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

const (
	defaultRequestIDHeader = "X-Request-Id"
	maxRequestIDLen        = 128
)

var (
	problemInternal    = []byte("{\"title\":\"Internal Server Error\",\"status\":500,\"code\":\"internal\",\"detail\":\"internal error\"}\n")
	problemUnavailable = []byte("{\"title\":\"Service Unavailable\",\"status\":503,\"code\":\"unavailable\",\"detail\":\"server busy\"}\n")
)

func writeProblem(w http.ResponseWriter, r *http.Request, status int, body []byte) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// RequestIDOption configures RequestID middleware.
type RequestIDOption func(*requestIDConfig)

type requestIDConfig struct {
	header         string
	incomingHeader string
	generator      func() string
}

// WithRequestIDHeader sets the response header name written by RequestID.
// The default is "X-Request-Id". An empty name is ignored.
func WithRequestIDHeader(name string) RequestIDOption {
	return func(c *requestIDConfig) {
		if name != "" {
			c.header = textproto.CanonicalMIMEHeaderKey(name)
		}
	}
}

// WithIncomingRequestIDHeader configures an incoming request header whose value
// RequestID reuses when it is non-empty, at most 128 bytes, and consists solely of
// printable non-whitespace ASCII bytes (0x21..0x7E). By default incoming headers
// are ignored and every request receives a freshly generated ID.
func WithIncomingRequestIDHeader(name string) RequestIDOption {
	return func(c *requestIDConfig) {
		if name != "" {
			c.incomingHeader = textproto.CanonicalMIMEHeaderKey(name)
		}
	}
}

// WithRequestIDGenerator overrides the ID generator used when no valid incoming
// request ID is reused and the request has none yet. The default uses crypto/rand.Text.
func WithRequestIDGenerator(fn func() string) RequestIDOption {
	return func(c *requestIDConfig) {
		if fn != nil {
			c.generator = fn
		}
	}
}

func isValidRequestID(s string) bool {
	if s == "" || len(s) > maxRequestIDLen {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// GetRequestID returns the request ID stored in ctx by RequestID, or "".
func GetRequestID(ctx context.Context) string {
	return channel.RequestID(ctx)
}

// RequestID returns middleware that attaches a request ID to each request's context
// and sets it on the response header (default "X-Request-Id").
// origo's internal error logs include the same ID as request_id, so a client's
// generic 500 can be traced to its cause.
//
// By default it generates a fresh ID using crypto/rand.Text for every request.
// Use WithIncomingRequestIDHeader to opt into reusing a validated incoming header.
// A request that already has an ID, from origo/log or another RequestID outside
// this one, keeps it unless that incoming header has a valid one.
func RequestID(opts ...RequestIDOption) func(http.Handler) http.Handler {
	cfg := requestIDConfig{
		header:    defaultRequestIDHeader,
		generator: rand.Text,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var id string
			if cfg.incomingHeader != "" {
				if candidate := r.Header.Get(cfg.incomingHeader); isValidRequestID(candidate) {
					id = candidate
				}
			}
			if id == "" {
				id = channel.RequestID(r.Context())
			}
			if id == "" {
				id = cfg.generator()
				if id == "" {
					id = rand.Text()
				}
			}
			w.Header().Set(cfg.header, id)
			r2 := r.WithContext(channel.WithRequestID(r.Context(), id))
			// net/http removes the temporary files of MultipartForm only from the request it made.
			defer func() { r.MultipartForm = r2.MultipartForm }()
			next.ServeHTTP(w, r2)
			// Propagate matched route pattern back to outer middlewares (such as Logger).
			if r2.Pattern != "" {
				r.Pattern = r2.Pattern
			}
		})
	}
}

// Logger returns middleware that emits a structured slog access log entry for each
// request, once it ended, containing method, path, pattern, status, bytes, duration,
// and request_id (when present in context). A request whose handler panics before
// it answers has the status 500; the panic goes on. If logger is nil,
// slog.Default() is used.
func Logger(logger *slog.Logger) func(http.Handler) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if !logger.Enabled(ctx, slog.LevelInfo) {
				next.ServeHTTP(w, r)
				return
			}
			start := time.Now()
			sw := &statusWriter{ResponseWriter: w}
			unanswered := http.StatusInternalServerError
			defer func() {
				status := sw.status
				if !sw.wroteHeader && !sw.hijacked {
					status = unanswered
				}
				var path string
				if r.URL != nil {
					path = r.URL.Path
				}
				var attrs [7]slog.Attr
				n := 6
				attrs[0] = slog.String("method", r.Method)
				attrs[1] = slog.String("path", path)
				attrs[2] = slog.String("pattern", r.Pattern)
				attrs[3] = slog.Int("status", status)
				attrs[4] = slog.Int64("bytes", sw.bytes)
				attrs[5] = slog.Duration("duration", time.Since(start))
				if id := GetRequestID(ctx); id != "" {
					attrs[6] = slog.String("request_id", id)
					n = 7
				}
				logger.LogAttrs(ctx, slog.LevelInfo, "http request", attrs[:n]...)
			}()
			next.ServeHTTP(sw.wrap(), r)
			unanswered = http.StatusOK
		})
	}
}

// Recoverer returns middleware that recovers from panics in downstream handlers, reports
// them as origo.Config.Errors says, invokes any non-nil onPanic callbacks, and writes a 500
// Internal Server Error application/problem+json response if headers have not yet been sent.
// Outside an origo app the panic is only logged.
// Panics with http.ErrAbortHandler are re-panicked unchanged per net/http convention.
func Recoverer(onPanic ...func(r *http.Request, recovered any)) func(http.Handler) http.Handler {
	var hooks []func(*http.Request, any)
	for _, fn := range onPanic {
		if fn != nil {
			hooks = append(hooks, fn)
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sw := &statusWriter{ResponseWriter: w}
			defer func() { //nolint:contextcheck // the report uses that of r
				rec := recover()
				if rec == nil {
					return
				}
				if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(http.ErrAbortHandler)
				}
				core.ReportFailure(channel.Key{}, r.Context(), "HTTP handler panicked", core.Recovered(channel.Key{}, rec), "method", r.Method, "path", r.URL.Path)
				for _, fn := range hooks {
					fn(r, rec)
				}
				if !sw.wroteHeader && !sw.hijacked {
					w.Header().Del("Content-Length")
					writeProblem(w, r, http.StatusInternalServerError, problemInternal)
				}
			}()
			next.ServeHTTP(sw.wrap(), r)
		})
	}
}

// Throttle returns middleware that limits concurrent in-flight requests to limit.
// Requests arriving while limit requests are already executing immediately receive a
// 503 Service Unavailable application/problem+json response.
// If limit <= 0, Throttle returns a no-op pass-through middleware.
func Throttle(limit int) func(http.Handler) http.Handler {
	if limit <= 0 {
		return func(next http.Handler) http.Handler { return next }
	}
	sem := make(chan struct{}, limit)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
				next.ServeHTTP(w, r)
			default:
				writeProblem(w, r, http.StatusServiceUnavailable, problemUnavailable)
			}
		})
	}
}

// NoCache returns middleware that disables client and proxy caching by setting
// Cache-Control: no-store, Pragma: no-cache, and Expires: 0 on every response.
func NoCache() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("Cache-Control", "no-store")
			h.Set("Pragma", "no-cache")
			h.Set("Expires", "0")
			next.ServeHTTP(w, r)
		})
	}
}

type headerEntry struct {
	key    string
	values []string
}

// Headers returns middleware that applies a cloned copy of h to every response
// before invoking the next handler, replacing any existing values for those keys.
// Mutating h after calling Headers has no effect.
func Headers(h http.Header) func(http.Handler) http.Handler {
	if len(h) == 0 {
		return func(next http.Handler) http.Handler { return next }
	}
	canon := make(http.Header, len(h))
	for k, vals := range h {
		if len(vals) == 0 {
			continue
		}
		ck := textproto.CanonicalMIMEHeaderKey(k)
		canon[ck] = append(canon[ck], vals...)
	}
	if len(canon) == 0 {
		return func(next http.Handler) http.Handler { return next }
	}
	entries := make([]headerEntry, 0, len(canon))
	for k, vals := range canon {
		entries = append(entries, headerEntry{key: k, values: slices.Clone(vals)})
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hdr := w.Header()
			for _, e := range entries {
				if len(e.values) == 1 {
					hdr.Set(e.key, e.values[0])
				} else {
					hdr[e.key] = slices.Clone(e.values)
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// statusWriter records response status, bytes written, and hijack state while
// preserving http.ResponseController (via Unwrap) and optional Flusher/Hijacker interfaces.
type statusWriter struct {
	http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
	hijacked    bool
}

func (w *statusWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	if code >= 100 && code <= 199 && code != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.status = code
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) flush() {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	w.ResponseWriter.(http.Flusher).Flush()
}

func (w *statusWriter) hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := w.ResponseWriter.(http.Hijacker).Hijack()
	if err == nil {
		w.hijacked = true
	}
	return conn, rw, err
}

type (
	statusFlusher       struct{ *statusWriter }
	statusHijacker      struct{ *statusWriter }
	statusFlushHijacker struct{ *statusWriter }
)

func (w statusFlusher) Flush()                                             { w.flush() }
func (w statusHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error)      { return w.hijack() }
func (w statusFlushHijacker) Flush()                                       { w.flush() }
func (w statusFlushHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) { return w.hijack() }

// wrap exposes Flusher and Hijacker only when the wrapped ResponseWriter implements them.
func (w *statusWriter) wrap() http.ResponseWriter {
	_, f := w.ResponseWriter.(http.Flusher)
	_, h := w.ResponseWriter.(http.Hijacker)
	switch {
	case f && h:
		return statusFlushHijacker{w}
	case f:
		return statusFlusher{w}
	case h:
		return statusHijacker{w}
	}
	return w
}

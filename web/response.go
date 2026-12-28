package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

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

func applyResponseHeaders(w http.ResponseWriter, hdrs []channel.ResponseHeader) {
	for _, h := range hdrs {
		if h.Add {
			w.Header().Add(h.Name, h.Value)
		} else {
			w.Header().Set(h.Name, h.Value)
		}
	}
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

func (e *endpoint) reply(ctx context.Context, w http.ResponseWriter, out any, hdrs []channel.ResponseHeader) error {
	info := e.out
	status := e.status
	if n := info.Status(out); n != 0 {
		status = n
	}
	if info.Statuses != nil && !slices.Contains(info.Statuses, status) {
		e.cmd.ReportFailure(channel.Key{}, ctx, "http", "invalid output", fmt.Errorf("the status %d isn't in the tag of the output", status))
		return core.Internal
	}
	var payload []byte
	raw, setJSONContentType := false, false
	if info.Result != nil && !info.HeaderOnly && !noBody(status) {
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
			if err := channel.WriteResultJSON(buf, result, info.NoDuration); err != nil { // before the status
				e.cmd.ReportFailure(channel.Key{}, ctx, "http", "the output can't be JSON", err)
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
	if setJSONContentType {
		w.Header()["X-Content-Type-Options"] = nosniffHeader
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

// rawWriter records whether a raw Handler answered, so a later failure knows whether it may still write.
type rawWriter struct {
	http.ResponseWriter
	status          int // 0 until the first final one
	wrote, hijacked bool
}

func (w *rawWriter) answer(code int) {
	w.wrote = true
	if w.status == 0 && (code >= 200 || code == http.StatusSwitchingProtocols) {
		w.status = code
	}
}

func (w *rawWriter) WriteHeader(code int) {
	w.answer(code)
	w.ResponseWriter.WriteHeader(code)
}

func (w *rawWriter) Write(b []byte) (int, error) {
	w.answer(http.StatusOK)
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the other methods of the real writer.
func (w *rawWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *rawWriter) flush() {
	w.answer(http.StatusOK)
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

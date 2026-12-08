package middleware

import (
	"compress/gzip"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// Compress returns middleware that gzip-compresses responses when the client
// advertises gzip support in Accept-Encoding. It pools *gzip.Writer instances,
// sets Vary: Accept-Encoding on compressible responses, removes Content-Length
// when compressing, and skips HEAD, 204, 205, 304, protocol upgrades, and
// already-encoded responses.
//
// If level is outside the valid gzip range ([gzip.HuffmanOnly]..[gzip.BestCompression]),
// [gzip.DefaultCompression] is used.
func Compress(level int) func(http.Handler) http.Handler {
	if level < gzip.HuffmanOnly || level > gzip.BestCompression {
		level = gzip.DefaultCompression
	}
	pool := &sync.Pool{
		New: func() any {
			gz, _ := gzip.NewWriterLevel(io.Discard, level)
			return gz
		},
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead || r.Header.Get("Upgrade") != "" {
				next.ServeHTTP(w, r)
				return
			}
			cw := &compressWriter{
				ResponseWriter: w,
				pool:           pool,
				clientAccepts:  acceptsGzip(r),
			}
			defer cw.close()
			next.ServeHTTP(cw, r)
		})
	}
}

func acceptsGzip(r *http.Request) bool {
	gzipQ := -1.0
	starQ := -1.0
	for _, hdr := range r.Header.Values("Accept-Encoding") {
		for item := range strings.SplitSeq(hdr, ",") {
			coding, params, hasParams := strings.Cut(item, ";")
			coding = strings.TrimSpace(coding)
			if coding == "" {
				continue
			}
			q := 1.0
			if hasParams {
				q = parseQValue(params)
			}
			if strings.EqualFold(coding, "gzip") {
				gzipQ = q
			} else if coding == "*" {
				starQ = q
			}
		}
	}
	if gzipQ >= 0 {
		return gzipQ > 0
	}
	return starQ > 0
}

func parseQValue(params string) float64 {
	for param := range strings.SplitSeq(params, ";") {
		k, v, ok := strings.Cut(param, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "q") {
			q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil || math.IsNaN(q) || q < 0 || q > 1 {
				return 0
			}
			return q
		}
	}
	return 1
}

func isCompressibleStatus(code int) bool {
	return code != http.StatusSwitchingProtocols &&
		code != http.StatusNoContent &&
		code != http.StatusResetContent &&
		code != http.StatusNotModified
}

func addVary(h http.Header, value string) {
	for _, existing := range h.Values("Vary") {
		for part := range strings.SplitSeq(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(part), value) {
				return
			}
		}
	}
	h.Add("Vary", value)
}

type compressWriter struct {
	http.ResponseWriter
	pool          *sync.Pool
	gz            *gzip.Writer
	clientAccepts bool
	wroteHeader   bool
	compressing   bool
}

func (w *compressWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	if code >= 100 && code <= 199 && code != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.wroteHeader = true
	if !isCompressibleStatus(code) || w.Header().Get("Content-Encoding") != "" || w.Header().Get("Upgrade") != "" {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	addVary(w.Header(), "Accept-Encoding")
	if w.clientAccepts {
		w.compressing = true
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Del("Content-Length")
		gz := w.pool.Get().(*gzip.Writer)
		gz.Reset(w.ResponseWriter)
		w.gz = gz
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *compressWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		if w.clientAccepts && w.Header().Get("Content-Encoding") == "" && len(p) > 0 {
			if _, hasCT := w.Header()["Content-Type"]; !hasCT {
				w.Header().Set("Content-Type", http.DetectContentType(p))
			}
		}
		w.WriteHeader(http.StatusOK)
	}
	if w.compressing {
		return w.gz.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

// Flush flushes the gzip compressor (when active) and the underlying ResponseWriter if it implements http.Flusher.
func (w *compressWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.gz != nil {
		_ = w.gz.Flush()
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap exposes the underlying ResponseWriter for http.ResponseController.
func (w *compressWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *compressWriter) close() {
	if w.gz == nil {
		return
	}
	_ = w.gz.Close()
	w.gz.Reset(io.Discard)
	w.pool.Put(w.gz)
	w.gz = nil
}

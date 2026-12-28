package web_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
)

type httpBenchmarkGet struct {
	ID    int `json:"id" http:"path=id" validate:"gt=0"`
	Limit int `json:"limit" http:"query=limit" validate:"gte=1,lte=50"`
}

type httpBenchmarkPage struct {
	ID    int `json:"id"`
	Limit int `json:"limit"`
}

type httpBenchmarkJob struct {
	Name  string        `json:"name" validate:"required,min=3,max=64"`
	Delay time.Duration `json:"delay" validate:"gte=10ms,lte=1m"`
}

type httpBenchmarkMissing struct {
	core.NotFound[httpBenchmarkMissing]
	ID int `json:"id"`
}

// discardWriter is a reusable http.ResponseWriter, so the loop measures the handler and not httptest.
type discardWriter struct {
	header http.Header
	code   int
}

func (w *discardWriter) Header() http.Header { return w.header }

func (w *discardWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}

func (w *discardWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return len(p), nil
}

func (w *discardWriter) reset() {
	clear(w.header)
	w.code = 0
}

type httpBenchmarkCase struct {
	method, target, payload string
	status                  int
	mediaType, bodyFragment string
}

func (c httpBenchmarkCase) request(ctx context.Context) (*http.Request, *strings.Reader) {
	reader := strings.NewReader(c.payload)
	req := httptest.NewRequestWithContext(ctx, c.method, c.target, reader)
	if c.payload != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, reader
}

// serve replays req and reports the status. Only the body reader is rewound between runs.
func (c httpBenchmarkCase) serve(handler http.Handler, w *discardWriter, req *http.Request, reader *strings.Reader) int {
	if c.payload != "" {
		reader.Reset(c.payload)
		req.Body = io.NopCloser(reader)
	}
	w.reset()
	handler.ServeHTTP(w, req)
	return w.code
}

func runHTTPBenchmark(b *testing.B, app *core.App, c httpBenchmarkCase) {
	b.Helper()
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	b.Cleanup(func() { slog.SetDefault(logger) })

	handler, err := web.Handler(app)
	if err != nil {
		b.Fatal(err)
	}
	// Check the full response once, outside the measured loops.
	req, _ := c.request(b.Context())
	check := httptest.NewRecorder()
	handler.ServeHTTP(check, req)
	gotType, _, err := mime.ParseMediaType(check.Header().Get("Content-Type"))
	if check.Code != c.status || err != nil || gotType != c.mediaType || !bytes.Contains(check.Body.Bytes(), []byte(c.bodyFragment)) {
		b.Fatalf("response = %d %q %s", check.Code, gotType, check.Body)
	}

	b.Run("serial", func(b *testing.B) {
		b.ReportAllocs()
		req, reader := c.request(b.Context())
		w := &discardWriter{header: http.Header{}}
		for b.Loop() {
			if got := c.serve(handler, w, req, reader); got != c.status {
				b.Fatalf("status = %d, want %d", got, c.status)
			}
		}
	})
	b.Run("parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			req, reader := c.request(b.Context())
			w := &discardWriter{header: http.Header{}}
			for pb.Next() {
				if got := c.serve(handler, w, req, reader); got != c.status {
					b.Errorf("status = %d, want %d", got, c.status)
					return
				}
			}
		})
	})
}

func BenchmarkHTTP_Get(b *testing.B) {
	app := boot.New(core.App{}, web.New(web.Config{}))
	app.HTTP("GET /jobs/{id}").Command(func(_ context.Context, in httpBenchmarkGet) (httpBenchmarkPage, core.NoErrors) {
		return httpBenchmarkPage(in), nil
	})
	runHTTPBenchmark(b, app, httpBenchmarkCase{http.MethodGet, "/jobs/123?limit=10", "", http.StatusOK, "application/json", `"id":123`})
}

func BenchmarkHTTP_PostJSON(b *testing.B) {
	app := boot.New(core.App{}, web.New(web.Config{}))
	app.HTTP("POST /jobs").Command(func(_ context.Context, in httpBenchmarkJob) (httpBenchmarkJob, core.NoErrors) {
		in.Delay *= 2
		return in, nil
	})
	runHTTPBenchmark(b, app, httpBenchmarkCase{http.MethodPost, "/jobs", `{"name":"nightly","delay":"100ms"}`, http.StatusOK, "application/json", `"delay":"200ms"`})
}

func BenchmarkHTTP_Error(b *testing.B) {
	app := boot.New(core.App{}, web.New(web.Config{}))
	app.HTTP("GET /jobs/{id}").Command(func(_ context.Context, in httpBenchmarkGet) (core.NoOutput, core.Err[httpBenchmarkMissing]) {
		return core.NoOutput{}, httpBenchmarkMissing{ID: in.ID}
	})
	runHTTPBenchmark(b, app, httpBenchmarkCase{http.MethodGet, "/jobs/123?limit=10", "", http.StatusNotFound, "application/problem+json", `"id":123`})
}

// Requests outside /api/ must not pay for CORS: outside allocates no more than disabled.
func BenchmarkHTTP_CORS(b *testing.B) {
	for _, c := range []struct {
		name, path string
		cfg        web.Config
	}{
		{"disabled", "/jobs/123?limit=10", web.Config{DisableCORS: true}},
		{"outside", "/jobs/123?limit=10", web.Config{}},
		{"inside", "/api/jobs/123?limit=10", web.Config{}},
	} {
		b.Run(c.name, func(b *testing.B) {
			app := boot.New(core.App{}, web.New(c.cfg))
			get := func(_ context.Context, in httpBenchmarkGet) (httpBenchmarkPage, core.NoErrors) {
				return httpBenchmarkPage(in), nil
			}
			app.HTTP("GET /jobs/{id}").Command(get)
			app.HTTP("GET /api/jobs/{id}").Command(get)
			handler, err := web.Handler(app)
			if err != nil {
				b.Fatal(err)
			}
			req := httptest.NewRequestWithContext(b.Context(), http.MethodGet, c.path, nil)
			req.Header.Set("Origin", "https://app.example.com")
			w := &discardWriter{header: http.Header{}}
			b.ReportAllocs()
			for b.Loop() {
				w.reset()
				if handler.ServeHTTP(w, req); w.code != http.StatusOK {
					b.Fatalf("status = %d", w.code)
				}
			}
		})
	}
}

func BenchmarkHTTP_MountedMCP(b *testing.B) {
	app := boot.New(core.App{}, web.New(web.Config{}), mcp.New(mcp.Config{Path: "/mcp"}))
	app.MCP("job_create").Command(func(_ context.Context, in httpBenchmarkJob) (httpBenchmarkJob, core.NoErrors) {
		in.Delay *= 2
		return in, nil
	})
	runHTTPBenchmark(b, app, httpBenchmarkCase{http.MethodPost, "http://localhost/mcp",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"job_create","arguments":{"name":"nightly","delay":"100ms"}}}`,
		http.StatusOK, "application/json", `\"delay\":\"200ms\"`})
}

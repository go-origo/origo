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

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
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
	gowuwu.NotFound[httpBenchmarkMissing]
	ID int `json:"id"`
}

func runHTTPBenchmark(b *testing.B, app *gowuwu.App, method, target, payload string, status int, mediaType, bodyFragment string) {
	b.Helper()
	b.ReportAllocs()
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	b.Cleanup(func() { slog.SetDefault(logger) })

	handler, err := web.Handler(app)
	if err != nil {
		b.Fatal(err)
	}
	reader := strings.NewReader(payload)
	req := httptest.NewRequestWithContext(b.Context(), method, target, reader)
	if payload != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	check := httptest.NewRecorder()
	handler.ServeHTTP(check, req)
	gotType, _, err := mime.ParseMediaType(check.Header().Get("Content-Type"))
	if check.Code != status || err != nil || gotType != mediaType || !bytes.Contains(check.Body.Bytes(), []byte(bodyFragment)) {
		b.Fatalf("response = %d %q %s", check.Code, gotType, check.Body)
	}

	for b.Loop() {
		if payload != "" {
			reader.Reset(payload)
			req.Body = io.NopCloser(reader)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != status {
			b.Fatalf("response = %d %s", rec.Code, rec.Body)
		}
	}
}

func BenchmarkHTTP_Get(b *testing.B) {
	app := gowuwu.New(gowuwu.App{}, web.New(web.Config{}))
	app.HTTP("GET /jobs/{id}").Command(func(_ context.Context, in httpBenchmarkGet) (httpBenchmarkPage, gowuwu.NoErrors) {
		return httpBenchmarkPage(in), nil
	})
	runHTTPBenchmark(b, app, http.MethodGet, "/jobs/123?limit=10", "", http.StatusOK, "application/json", `"id":123`)
}

func BenchmarkHTTP_PostJSON(b *testing.B) {
	app := gowuwu.New(gowuwu.App{}, web.New(web.Config{}))
	app.HTTP("POST /jobs").Command(func(_ context.Context, in httpBenchmarkJob) (httpBenchmarkJob, gowuwu.NoErrors) {
		in.Delay *= 2
		return in, nil
	})
	runHTTPBenchmark(b, app, http.MethodPost, "/jobs", `{"name":"nightly","delay":"100ms"}`, http.StatusOK, "application/json", `"delay":"200ms"`)
}

func BenchmarkHTTP_Error(b *testing.B) {
	app := gowuwu.New(gowuwu.App{}, web.New(web.Config{}))
	app.HTTP("GET /jobs/{id}").Command(func(_ context.Context, in httpBenchmarkGet) (gowuwu.NoOutput, gowuwu.Err[httpBenchmarkMissing]) {
		return gowuwu.NoOutput{}, httpBenchmarkMissing{ID: in.ID}
	})
	runHTTPBenchmark(b, app, http.MethodGet, "/jobs/123?limit=10", "", http.StatusNotFound, "application/problem+json", `"id":123`)
}

func BenchmarkHTTP_MountedMCP(b *testing.B) {
	app := gowuwu.New(gowuwu.App{}, web.New(web.Config{}), mcp.New(mcp.Config{Path: "/mcp"}))
	app.MCP("job_create").Command(func(_ context.Context, in httpBenchmarkJob) (httpBenchmarkJob, gowuwu.NoErrors) {
		in.Delay *= 2
		return in, nil
	})
	runHTTPBenchmark(b, app, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"job_create","arguments":{"name":"nightly","delay":"100ms"}}}`,
		http.StatusOK, "application/json", `\"delay\":\"200ms\"`)
}

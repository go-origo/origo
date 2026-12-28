package middleware_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/web/middleware"
)

func TestLoggerAndWebIntegration(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	type jobIn struct {
		ID string `json:"id"`
	}
	app := boot.New(core.App{}, web.New(web.Config{
		Middleware: []func(http.Handler) http.Handler{
			middleware.RequestID(middleware.WithRequestIDGenerator(func() string { return "req-42" })),
			middleware.Logger(log),
			middleware.Recoverer(),
		},
	}))
	app.HTTP("GET /jobs/{id}").Command(func(_ context.Context, in jobIn) (string, core.NoErrors) {
		return in.ID, nil
	})
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/99", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("unmarshal log line %q: %v", buf.String(), err)
	}
	if entry["msg"] != "http request" ||
		entry["method"] != "GET" ||
		entry["path"] != "/jobs/99" ||
		entry["pattern"] != "GET /jobs/{id}" ||
		entry["status"] != float64(200) ||
		entry["bytes"] != float64(len(`"99"`)) ||
		entry["request_id"] != "req-42" {
		t.Fatalf("unexpected log entry: %v", entry)
	}
	if _, ok := entry["duration"]; !ok {
		t.Fatalf("missing duration in log entry: %v", entry)
	}

	// Without RequestID, request_id attribute is omitted; 1xx does not stick as final status;
	// empty handler defaults to 200.
	buf.Reset()
	plain := middleware.Logger(log)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hints" {
			w.WriteHeader(http.StatusEarlyHints)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "ok")
			return
		}
		// Return without calling WriteHeader/Write -> implicit 200.
	}))
	// Test 103 Early Hints over a real httptest.Server (httptest.ResponseRecorder locks on 1xx).
	hintSrv := httptest.NewServer(plain)
	hintResp, err := http.Post(hintSrv.URL+"/hints", "", nil)
	if err != nil {
		hintSrv.Close()
		t.Fatal(err)
	}
	_, _ = io.ReadAll(hintResp.Body)
	_ = hintResp.Body.Close()
	hintSrv.Close() // waits for server handler goroutine to finish logging to buf
	var hintEntry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &hintEntry); err != nil {
		t.Fatal(err)
	}
	if hintEntry["status"] != float64(http.StatusCreated) || hintEntry["bytes"] != float64(2) {
		t.Fatalf("hintEntry = %v", hintEntry)
	}
	if _, hasID := hintEntry["request_id"]; hasID {
		t.Fatalf("unexpected request_id in entry: %v", hintEntry)
	}

	buf.Reset()
	plain.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/empty", nil))
	var emptyEntry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &emptyEntry); err != nil {
		t.Fatal(err)
	}
	if emptyEntry["status"] != float64(http.StatusOK) || emptyEntry["bytes"] != float64(0) {
		t.Fatalf("emptyEntry = %v", emptyEntry)
	}

	// Disabled logger level skips logging cleanly.
	buf.Reset()
	errOnly := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError}))
	middleware.Logger(errOnly)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/quiet", nil))
	if buf.Len() != 0 {
		t.Fatalf("expected no log at LevelError, got %q", buf.String())
	}

	// Nil logger defaults to slog.Default() without panicking.
	middleware.Logger(nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/default", nil))
}

// A panic passes through Logger unchanged, and its request still has a line.
func TestLoggerWritesThePanickedRequest(t *testing.T) {
	for path, want := range map[string]string{
		"/before": "status=500 bytes=0",
		"/after":  "status=202 bytes=2",
	} {
		var buf bytes.Buffer
		h := middleware.Logger(slog.New(slog.NewTextHandler(&buf, nil)))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/after" {
				w.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(w, "ok")
			}
			panic("boom")
		}))
		func() {
			defer func() {
				if p := recover(); p != "boom" {
					t.Errorf("%s: recovered %v", path, p)
				}
			}()
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
		}()
		if strings.Count(buf.String(), "\n") != 1 || !strings.Contains(buf.String(), want) {
			t.Errorf("%s: log = %q, want %s", path, buf.String(), want)
		}
	}
}

func TestLoggerAndRecovererResponseControllerUnwrap(t *testing.T) {
	var (
		hasFlusher, hasHijacker atomic.Bool
		deadlineOK, flushOK     atomic.Bool
	)
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))

	base := middleware.Logger(log)(middleware.Recoverer()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hijack" {
			conn, rw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nhijk")
			_ = rw.Flush()
			_ = conn.Close()
			return
		}
		_, f := w.(http.Flusher)
		_, hj := w.(http.Hijacker)
		hasFlusher.Store(f)
		hasHijacker.Store(hj)
		rc := http.NewResponseController(w)
		deadlineOK.Store(rc.SetWriteDeadline(time.Now().Add(time.Second)) == nil)
		_, _ = io.WriteString(w, "streamed")
		flushOK.Store(rc.Flush() == nil)
	})))

	// ResponseRecorder implements Flusher but not Hijacker.
	base.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/rec", nil))
	if !hasFlusher.Load() || hasHijacker.Load() {
		t.Fatalf("ResponseRecorder capabilities: flusher=%v hijacker=%v, want true false", hasFlusher.Load(), hasHijacker.Load())
	}

	// Real httptest.Server supports Flusher, Hijacker, and SetWriteDeadline via Unwrap.
	srv := httptest.NewServer(base)

	resp, err := http.Get(srv.URL + "/live")
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	hResp, err := http.Get(srv.URL + "/hijack")
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	hBody, _ := io.ReadAll(hResp.Body)
	_ = hResp.Body.Close()
	srv.Close()

	if string(body) != "streamed" || !hasFlusher.Load() || !hasHijacker.Load() || !deadlineOK.Load() || !flushOK.Load() {
		t.Fatalf("live capabilities: body=%q flusher=%v hijacker=%v deadline=%v flush=%v",
			body, hasFlusher.Load(), hasHijacker.Load(), deadlineOK.Load(), flushOK.Load())
	}
	if string(hBody) != "hijk" {
		t.Fatalf("hijacked response = %q, want hijk", hBody)
	}
}

func TestRecoverer(t *testing.T) {
	t.Run("before_write_returns_problem_json", func(t *testing.T) {
		var caught any
		var caughtPath string
		h := middleware.Recoverer(nil, func(r *http.Request, rec any) {
			caughtPath = r.URL.Path
			caught = rec
		})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "999")
			panic("boom")
		}))

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/explode", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if rec.Header().Get("Content-Type") != "application/problem+json" ||
			rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
			rec.Header().Get("Content-Length") != "" {
			t.Fatalf("unexpected headers: %v", rec.Header())
		}
		var prob map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &prob); err != nil {
			t.Fatalf("unmarshal problem: %v", err)
		}
		if prob["status"] != float64(500) || prob["code"] != "internal" {
			t.Fatalf("unexpected problem: %v", prob)
		}
		if caught != "boom" || caughtPath != "/explode" {
			t.Fatalf("hook got (%v, %q), want (boom, /explode)", caught, caughtPath)
		}

		// HEAD panic has no body.
		headRec := httptest.NewRecorder()
		h.ServeHTTP(headRec, httptest.NewRequest(http.MethodHead, "/explode", nil))
		if headRec.Code != http.StatusInternalServerError || headRec.Body.Len() != 0 {
			t.Fatalf("HEAD panic = %d body=%q", headRec.Code, headRec.Body.String())
		}
	})

	t.Run("after_write_does_not_overwrite", func(t *testing.T) {
		called := false
		h := middleware.Recoverer(func(*http.Request, any) { called = true })(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "partial")
			panic([]int{1, 2}) // uncomparable value must not panic during ErrAbortHandler check
		}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/partial", nil))
		if !called || rec.Code != http.StatusOK || rec.Body.String() != "partial" {
			t.Fatalf("after-write panic = called:%v status:%d body:%q", called, rec.Code, rec.Body.String())
		}
	})

	t.Run("repanics_ErrAbortHandler", func(t *testing.T) {
		called := false
		h := middleware.Recoverer(func(*http.Request, any) { called = true })(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		}))
		defer func() {
			rec := recover()
			if rec != http.ErrAbortHandler {
				t.Fatalf("recover() = %v, want http.ErrAbortHandler", rec)
			}
			if called {
				t.Fatal("onPanic hook must not run for http.ErrAbortHandler")
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/abort", nil))
		t.Fatal("expected http.ErrAbortHandler to re-panic")
	})
}

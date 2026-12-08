package middleware_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/web/middleware"
)

func TestRequestID(t *testing.T) {
	var nilCtx context.Context
	if got := middleware.GetRequestID(nilCtx); got != "" {
		t.Fatalf("GetRequestID(nil) = %q, want empty", got)
	}
	if got := middleware.GetRequestID(context.Background()); got != "" {
		t.Fatalf("GetRequestID(Background) = %q, want empty", got)
	}

	t.Run("default_generates_and_ignores_incoming", func(t *testing.T) {
		var ctxID string
		h := middleware.RequestID()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctxID = middleware.GetRequestID(r.Context())
			w.WriteHeader(http.StatusOK)
		}))
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set("X-Request-Id", "spoofed-id")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		hdrID := rec.Header().Get("X-Request-Id")
		if hdrID == "" || hdrID == "spoofed-id" || hdrID != ctxID {
			t.Fatalf("hdrID=%q ctxID=%q, expected fresh non-spoofed ID", hdrID, ctxID)
		}
		// Second request gets a different ID.
		rec2 := httptest.NewRecorder()
		h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/test", nil))
		if rec2.Header().Get("X-Request-Id") == hdrID {
			t.Fatalf("two requests produced identical ID %q", hdrID)
		}
	})

	t.Run("incoming_validation_and_custom_options", func(t *testing.T) {
		var seq atomic.Int32
		h := middleware.RequestID(
			middleware.WithRequestIDHeader("x-correlation-id"),
			middleware.WithRequestIDHeader(""), // ignored
			middleware.WithIncomingRequestIDHeader("x-correlation-id"),
			middleware.WithRequestIDGenerator(func() string {
				if seq.Add(1) == 1 {
					return "" // forces fallback to crypto/rand.Text
				}
				return "gen-id"
			}),
		)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, middleware.GetRequestID(r.Context()))
		}))

		valid128 := strings.Repeat("a", 128)
		for _, tc := range []struct {
			name     string
			incoming string
			reuse    bool
		}{
			{"empty", "", false},
			{"valid simple", "req-123_ABC.~!", true},
			{"valid 128 bytes", valid128, true},
			{"too long 129 bytes", strings.Repeat("a", 129), false},
			{"space rejected", "abc def", false},
			{"crlf injection rejected", "abc\r\nX-Evil: 1", false},
			{"nul rejected", "abc\x00def", false},
			{"del rejected", "abc\x7fdef", false},
			{"non-ascii rejected", "café", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/", nil)
				if tc.incoming != "" {
					req.Header.Set("X-Correlation-Id", tc.incoming)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				got := rec.Header().Get("X-Correlation-Id")
				if got == "" || got != rec.Body.String() {
					t.Fatalf("header %q != body %q", got, rec.Body.String())
				}
				if tc.reuse && got != tc.incoming {
					t.Fatalf("got %q, want reused %q", got, tc.incoming)
				}
				if !tc.reuse && got == tc.incoming {
					t.Fatalf("unsafe incoming ID %q was accepted", tc.incoming)
				}
			})
		}
	})

	t.Run("pattern_propagates_to_outer_middleware", func(t *testing.T) {
		var outerPattern string
		outer := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r)
				outerPattern = r.Pattern
			})
		}
		mux := http.NewServeMux()
		mux.HandleFunc("GET /items/{id}", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		h := outer(middleware.RequestID()(mux))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/items/9", nil))
		if outerPattern != "GET /items/{id}" {
			t.Fatalf("outerPattern = %q, want GET /items/{id}", outerPattern)
		}
	})
}

func TestLoggerAndWebIntegration(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	type jobIn struct {
		ID string `json:"id"`
	}
	app := core.New(core.App{}, web.New(web.Config{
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

func gunzip(t *testing.T, data []byte) string {
	t.Helper()
	r, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer func() { _ = r.Close() }()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read gzip: %v", err)
	}
	return string(out)
}

func TestCompress(t *testing.T) {
	payload := strings.Repeat("hello origo compression! ", 64)

	t.Run("negotiation_and_headers", func(t *testing.T) {
		h := middleware.Compress(gzip.DefaultCompression)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "9999")
			_, _ = io.WriteString(w, payload)
		}))

		for _, tc := range []struct {
			name     string
			ae       string
			compress bool
		}{
			{"plain gzip", "gzip", true},
			{"gzip uppercase", "GZIP", true},
			{"list with gzip", "br, gzip, deflate", true},
			{"gzip q=0.5", "gzip;q=0.5", true},
			{"wildcard accepts", "*", true},
			{"gzip q=0 rejects", "gzip;q=0", false},
			{"gzip q=0.000 rejects", "gzip; q=0.000", false},
			{"gzip q=0 overrides wildcard", "gzip;q=0, *;q=1", false},
			{"invalid q fail closed", "gzip;q=nope", false},
			{"no gzip", "deflate, br", false},
			{"empty header", "", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/data", nil)
				if tc.ae != "" {
					req.Header.Set("Accept-Encoding", tc.ae)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d", rec.Code)
				}
				if !strings.Contains(strings.Join(rec.Header().Values("Vary"), ","), "Accept-Encoding") {
					t.Fatalf("missing Vary: Accept-Encoding: %v", rec.Header())
				}
				if tc.compress {
					if rec.Header().Get("Content-Encoding") != "gzip" {
						t.Fatalf("Content-Encoding = %q, want gzip", rec.Header().Get("Content-Encoding"))
					}
					if rec.Header().Get("Content-Length") != "" {
						t.Fatalf("Content-Length was not removed: %q", rec.Header().Get("Content-Length"))
					}
					if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
						t.Fatalf("Content-Type = %q, want text/plain sniffed from plaintext", ct)
					}
					if got := gunzip(t, rec.Body.Bytes()); got != payload {
						t.Fatalf("gunzip mismatch: len=%d want=%d", len(got), len(payload))
					}
				} else {
					if rec.Header().Get("Content-Encoding") != "" {
						t.Fatalf("unexpected Content-Encoding: %q", rec.Header().Get("Content-Encoding"))
					}
					if rec.Body.String() != payload {
						t.Fatalf("uncompressed body mismatch")
					}
				}
			})
		}
	})

	t.Run("skips_special_cases_and_preserves_vary", func(t *testing.T) {
		h := middleware.Compress(999)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { // invalid level falls back safely
			switch r.URL.Path {
			case "/204":
				w.WriteHeader(http.StatusNoContent)
			case "/304":
				w.WriteHeader(http.StatusNotModified)
			case "/encoded":
				w.Header().Set("Content-Encoding", "br")
				_, _ = io.WriteString(w, "already-br")
			case "/vary-dup":
				w.Header().Set("Vary", "Origin, Accept-Encoding")
				_, _ = io.WriteString(w, "hi")
			case "/empty-200":
				w.WriteHeader(http.StatusOK)
			case "/head":
				w.Header().Set("Content-Length", "5")
				w.WriteHeader(http.StatusOK)
			case "/ws":
				w.WriteHeader(http.StatusSwitchingProtocols)
			}
		}))

		for _, path := range []string{"/204", "/304"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Header().Get("Content-Encoding") != "" || rec.Body.Len() != 0 {
				t.Fatalf("%s compressed unexpectedly: hdr=%v body=%d", path, rec.Header(), rec.Body.Len())
			}
		}

		// Already encoded response untouched.
		encReq := httptest.NewRequest(http.MethodGet, "/encoded", nil)
		encReq.Header.Set("Accept-Encoding", "gzip")
		encRec := httptest.NewRecorder()
		h.ServeHTTP(encRec, encReq)
		if encRec.Header().Get("Content-Encoding") != "br" || encRec.Body.String() != "already-br" {
			t.Fatalf("/encoded = hdr:%v body:%q", encRec.Header(), encRec.Body.String())
		}

		// HEAD is skipped.
		headReq := httptest.NewRequest(http.MethodHead, "/head", nil)
		headReq.Header.Set("Accept-Encoding", "gzip")
		headRec := httptest.NewRecorder()
		h.ServeHTTP(headRec, headReq)
		if headRec.Header().Get("Content-Encoding") != "" || headRec.Header().Get("Content-Length") != "5" {
			t.Fatalf("HEAD headers = %v", headRec.Header())
		}

		// WebSocket upgrade request is skipped.
		wsReq := httptest.NewRequest(http.MethodGet, "/ws", nil)
		wsReq.Header.Set("Accept-Encoding", "gzip")
		wsReq.Header.Set("Upgrade", "websocket")
		wsRec := httptest.NewRecorder()
		h.ServeHTTP(wsRec, wsReq)
		if wsRec.Header().Get("Content-Encoding") != "" {
			t.Fatalf("Upgrade request was compressed: %v", wsRec.Header())
		}

		// Vary: Accept-Encoding is not duplicated.
		varyReq := httptest.NewRequest(http.MethodGet, "/vary-dup", nil)
		varyReq.Header.Set("Accept-Encoding", "gzip")
		varyRec := httptest.NewRecorder()
		h.ServeHTTP(varyRec, varyReq)
		if vals := varyRec.Header().Values("Vary"); len(vals) != 1 || vals[0] != "Origin, Accept-Encoding" {
			t.Fatalf("Vary duplicated: %v", vals)
		}

		// Explicit WriteHeader(200) with zero body still produces valid empty gzip stream.
		emptyReq := httptest.NewRequest(http.MethodGet, "/empty-200", nil)
		emptyReq.Header.Set("Accept-Encoding", "gzip")
		emptyRec := httptest.NewRecorder()
		h.ServeHTTP(emptyRec, emptyReq)
		if emptyRec.Header().Get("Content-Encoding") != "gzip" || gunzip(t, emptyRec.Body.Bytes()) != "" {
			t.Fatalf("/empty-200 invalid gzip stream")
		}
	})

	t.Run("flush_unwrap_and_concurrency", func(t *testing.T) {
		var deadlineOK atomic.Bool
		h := middleware.Compress(gzip.BestSpeed)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			if rc.SetWriteDeadline(time.Now().Add(time.Second)) == nil {
				deadlineOK.Store(true)
			}
			if err := rc.Flush(); err != nil {
				t.Errorf("initial Flush: %v", err)
			}
			_, _ = io.WriteString(w, "chunk1-"+r.URL.Path)
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, "-chunk2")
		}))

		srv := httptest.NewServer(h)
		defer srv.Close()

		// Disable stdlib client auto-gzip so we can inspect raw Content-Encoding and gunzip ourselves.
		client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
		var wg sync.WaitGroup
		for i := range 16 {
			path := "/c" + string(rune('a'+i))
			wg.Go(func() {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path, nil)
				if err != nil {
					t.Errorf("new request: %v", err)
					return
				}
				req.Header.Set("Accept-Encoding", "gzip")
				resp, err := client.Do(req)
				if err != nil {
					t.Errorf("do: %v", err)
					return
				}
				raw, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.Header.Get("Content-Encoding") != "gzip" {
					t.Errorf("%s Content-Encoding = %q", path, resp.Header.Get("Content-Encoding"))
					return
				}
				want := "chunk1-" + path + "-chunk2"
				if got := gunzip(t, raw); got != want {
					t.Errorf("%s got %q, want %q", path, got, want)
				}
			})
		}
		wg.Wait()
		if !deadlineOK.Load() {
			t.Fatal("SetWriteDeadline via ResponseController.Unwrap failed")
		}
	})
}

func TestRealIP(t *testing.T) {
	run := func(mw func(http.Handler) http.Handler, remoteAddr string, headers map[string][]string) string {
		var got string
		h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.RemoteAddr
			w.WriteHeader(http.StatusOK)
		}))
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = remoteAddr
		for k, vals := range headers {
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
		return got
	}

	// Fail-closed when no trusted proxies are given or only invalid prefixes are given.
	for _, tc := range []struct {
		name string
		mw   func(http.Handler) http.Handler
	}{
		{"empty trusted", middleware.RealIP()},
		{"invalid zero prefix", middleware.RealIP(netip.Prefix{})},
	} {
		got := run(tc.mw, "10.0.0.1:1234", map[string][]string{
			"X-Forwarded-For": {"203.0.113.5"},
			"X-Real-IP":       {"203.0.113.6"},
		})
		if got != "10.0.0.1:1234" {
			t.Fatalf("%s rewrote RemoteAddr to %q", tc.name, got)
		}
	}

	trusted := middleware.RealIP(
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("fd00::/8"),
	)

	cases := []struct {
		name       string
		remoteAddr string
		headers    map[string][]string
		want       string
	}{
		{
			name:       "untrusted peer ignored",
			remoteAddr: "198.51.100.9:5555",
			headers:    map[string][]string{"X-Forwarded-For": {"203.0.113.5"}},
			want:       "198.51.100.9:5555",
		},
		{
			name:       "right_to_left_skips_trusted_hops_and_blocks_spoof",
			remoteAddr: "10.0.0.1:4321",
			headers:    map[string][]string{"X-Forwarded-For": {"1.1.1.1, 203.0.113.5, 10.0.0.2"}},
			want:       "203.0.113.5",
		},
		{
			name:       "multiple_xff_lines",
			remoteAddr: "10.0.0.1:4321",
			headers:    map[string][]string{"X-Forwarded-For": {"1.1.1.1, 198.51.100.7", "10.0.0.2, 127.0.0.1"}},
			want:       "198.51.100.7",
		},
		{
			name:       "all_hops_trusted_uses_leftmost",
			remoteAddr: "10.0.0.1:4321",
			headers:    map[string][]string{"X-Forwarded-For": {"10.1.2.3, 10.0.0.2"}},
			want:       "10.1.2.3",
		},
		{
			name:       "malformed_xff_fails_closed",
			remoteAddr: "10.0.0.1:4321",
			headers:    map[string][]string{"X-Forwarded-For": {"203.0.113.5, not-an-ip, 10.0.0.2"}, "X-Real-IP": {"203.0.113.9"}},
			want:       "10.0.0.1:4321",
		},
		{
			name:       "x_real_ip_when_no_xff",
			remoteAddr: "10.0.0.1:4321",
			headers:    map[string][]string{"X-Real-IP": {"203.0.113.9"}},
			want:       "203.0.113.9",
		},
		{
			name:       "malformed_x_real_ip_fails_closed",
			remoteAddr: "10.0.0.1:4321",
			headers:    map[string][]string{"X-Real-IP": {"bad-ip"}},
			want:       "10.0.0.1:4321",
		},
		{
			name:       "ipv4_mapped_ipv6_peer_and_client",
			remoteAddr: "[::ffff:127.0.0.1]:8080",
			headers:    map[string][]string{"X-Forwarded-For": {"::ffff:203.0.113.8"}},
			want:       "203.0.113.8",
		},
		{
			name:       "ipv6_peer_and_client",
			remoteAddr: "[fd00::1]:8080",
			headers:    map[string][]string{"X-Forwarded-For": {"2001:db8::42, fd00::2"}},
			want:       "2001:db8::42",
		},
		{
			name:       "bare_remote_addr_trusted",
			remoteAddr: "10.0.0.5",
			headers:    map[string][]string{"X-Forwarded-For": {"203.0.113.10"}},
			want:       "203.0.113.10",
		},
		{
			name:       "invalid_remote_addr_fails_closed",
			remoteAddr: "not-a-host",
			headers:    map[string][]string{"X-Forwarded-For": {"203.0.113.10"}},
			want:       "not-a-host",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := run(trusted, tc.remoteAddr, tc.headers); got != tc.want {
				t.Errorf("RemoteAddr = %q, want %q", got, tc.want)
			}
		})
	}

	// IPv4-mapped IPv6 prefix normalizes cleanly.
	mapped := middleware.RealIP(netip.MustParsePrefix("::ffff:10.0.0.0/104"))
	if got := run(mapped, "10.0.0.1:1234", map[string][]string{"X-Forwarded-For": {"203.0.113.5"}}); got != "203.0.113.5" {
		t.Fatalf("mapped prefix RemoteAddr = %q, want 203.0.113.5", got)
	}
}

func TestThrottle(t *testing.T) {
	// limit <= 0 is a no-op pass-through.
	noop := middleware.Throttle(0)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	noop.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("Throttle(0) = %d, want 200", rec.Code)
	}

	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	h := middleware.Throttle(2)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/panic" {
			panic("release permit")
		}
		entered <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
	}))

	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			r := httptest.NewRecorder()
			h.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/slow", nil))
			if r.Code != http.StatusOK {
				t.Errorf("in-flight status = %d, want 200", r.Code)
			}
		})
	}
	<-entered
	<-entered

	// Third concurrent request is immediately shed with 503 problem+json.
	shed := httptest.NewRecorder()
	h.ServeHTTP(shed, httptest.NewRequest(http.MethodGet, "/busy", nil))
	if shed.Code != http.StatusServiceUnavailable ||
		shed.Header().Get("Content-Type") != "application/problem+json" ||
		shed.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("shed response = %d headers=%v", shed.Code, shed.Header())
	}
	var prob map[string]any
	if err := json.Unmarshal(shed.Body.Bytes(), &prob); err != nil {
		t.Fatalf("unmarshal 503 problem: %v", err)
	}
	if prob["status"] != float64(503) || prob["code"] != "unavailable" {
		t.Fatalf("unexpected 503 problem: %v", prob)
	}

	// HEAD 503 has empty body.
	headShed := httptest.NewRecorder()
	h.ServeHTTP(headShed, httptest.NewRequest(http.MethodHead, "/busy", nil))
	if headShed.Code != http.StatusServiceUnavailable || headShed.Body.Len() != 0 {
		t.Fatalf("HEAD shed = %d body=%q", headShed.Code, headShed.Body.String())
	}

	close(release)
	wg.Wait()

	// Repeated panics inside throttled handler never leak permits.
	for range 3 {
		func() {
			defer func() { _ = recover() }()
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/panic", nil))
		}()
	}
	// Permits are available again.
	after := httptest.NewRecorder()
	h.ServeHTTP(after, httptest.NewRequest(http.MethodGet, "/ok", nil))
	if after.Code != http.StatusOK {
		t.Fatalf("after-panic request = %d, want 200", after.Code)
	}
}

func TestNoCacheAndHeaders(t *testing.T) {
	nc := middleware.NoCache()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	ncRec := httptest.NewRecorder()
	nc.ServeHTTP(ncRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if ncRec.Header().Get("Cache-Control") != "no-store" ||
		ncRec.Header().Get("Pragma") != "no-cache" ||
		ncRec.Header().Get("Expires") != "0" {
		t.Fatalf("NoCache headers = %v", ncRec.Header())
	}

	// Empty headers is a no-op.
	emptyH := middleware.Headers(nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	emptyRec := httptest.NewRecorder()
	emptyH.ServeHTTP(emptyRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if len(emptyRec.Header()) != 0 {
		t.Fatalf("Headers(nil) set headers: %v", emptyRec.Header())
	}

	// Caller map mutation after construction does not affect middleware.
	nonCanonical := "x-frame-options"
	src := http.Header{
		nonCanonical: {"DENY"},
		"X-Multi":    {"a", "b"},
		"X-Empty":    {},
	}
	mw := middleware.Headers(src)
	src[nonCanonical][0] = "ALLOWALL"
	src.Set("X-Injected", "evil")

	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !slices.Equal(w.Header().Values("X-Multi"), []string{"a", "b"}) {
			t.Errorf("X-Multi before handler mutation = %v, want [a b]", w.Header().Values("X-Multi"))
		}
		// Mutating response header must not leak to subsequent requests.
		w.Header()["X-Multi"][0] = "mutated"
		w.WriteHeader(http.StatusOK)
	}))
	for range 2 {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatalf("X-Frame-Options = %q, want DENY", rec.Header().Get("X-Frame-Options"))
		}
		if rec.Header().Get("X-Injected") != "" {
			t.Fatalf("caller mutation leaked: %v", rec.Header())
		}
		if !slices.Equal(rec.Header().Values("X-Multi"), []string{"mutated", "b"}) {
			t.Fatalf("X-Multi = %v, want [mutated b]", rec.Header().Values("X-Multi"))
		}
	}
}

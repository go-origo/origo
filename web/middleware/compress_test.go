package middleware_test

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo/web/middleware"
)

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

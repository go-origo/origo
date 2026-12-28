package middleware_test

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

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

	t.Run("keeps_the_id_of_an_outer_one", func(t *testing.T) {
		h := middleware.RequestID()(middleware.RequestID(
			middleware.WithRequestIDHeader("X-Trace"),
			middleware.WithIncomingRequestIDHeader("X-Trace"),
		)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, middleware.GetRequestID(r.Context()))
		})))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if id := rec.Header().Get("X-Request-Id"); id == "" || rec.Header().Get("X-Trace") != id || rec.Body.String() != id {
			t.Errorf("headers = %v, ctx = %q", rec.Header(), rec.Body)
		}
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Trace", "incoming")
		rec = httptest.NewRecorder()
		if h.ServeHTTP(rec, req); rec.Body.String() != "incoming" {
			t.Errorf("ctx = %q, want the ID of the header", rec.Body)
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

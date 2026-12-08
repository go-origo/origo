package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-origo/origo/web"
)

func TestStressAppEndpoints(t *testing.T) {
	h, err := web.Handler(newStressApp("127.0.0.1:0", nil))
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		method string
		target string
		body   string
		status int
		want   string
	}{
		{name: "ping", method: http.MethodGet, target: "/ping", status: http.StatusOK, want: "true"},
		{
			name: "echo large", method: http.MethodPost, target: "/echo/large",
			body: `{"items":[{"id":42,"name":"alpha"}]}`, status: http.StatusOK,
			want: `"items":[{"id":42,"name":"alpha"}]`,
		},
		{
			name: "list", method: http.MethodGet, target: "/list?n=1000",
			status: http.StatusOK, want: `{"id":999,"name":"benchmark item"}`,
		},
		{
			name: "middleware and resolver", method: http.MethodGet, target: "/mw/example",
			status: http.StatusOK, want: `"job":"EXAMPLE","depth":5`,
		},

		{
			name:   "get job",
			method: http.MethodGet,
			target: "/jobs/42?limit=10",
			status: http.StatusOK,
			want:   `"limit":10`,
		},
		{
			name:   "post job",
			method: http.MethodPost,
			target: "/jobs",
			body:   `{"name":"alpha","delay":"25ms","priority":3}`,
			status: http.StatusOK,
			want:   `"delay":"25ms"`,
		},
		{
			name:   "declared error",
			method: http.MethodGet,
			target: "/errors/42",
			status: http.StatusNotFound,
			want:   `"code":"job_missing"`,
		},
		{
			name:   "mounted mcp",
			method: http.MethodPost,
			target: "/mcp",
			body:   `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"job_create","arguments":{"name":"alpha","delay":"25ms","priority":3}}}`,
			status: http.StatusOK,
			want:   `"isError":false`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://localhost"+tc.target, strings.NewReader(tc.body))
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.status, rec.Body)
			}
			if !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("body = %s, want %q", rec.Body, tc.want)
			}
		})
	}
}

func TestStressMetrics(t *testing.T) {
	server, listener, err := listenMetrics(t.Context(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	for _, path := range []string{"/metrics", "/metrics/gc"} {
		resp, err := http.Get("http://" + listener.Addr().String() + path)
		if err != nil {
			t.Fatal(err)
		}
		var snapshot map[string]json.RawMessage
		err = json.NewDecoder(resp.Body).Decode(&snapshot)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || len(snapshot) != 9 {
			t.Fatalf("%s status=%d metrics=%d error=%v", path, resp.StatusCode, len(snapshot), err)
		}
	}
}

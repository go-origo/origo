package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gowuwu/gowuwu/web"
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
			req := httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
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

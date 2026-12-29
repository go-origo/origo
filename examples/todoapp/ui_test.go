package main

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/examples/todoapp/app"
	"github.com/go-origo/origo/examples/todoapp/auth"
	"github.com/go-origo/origo/examples/todoapp/config"
	"github.com/go-origo/origo/examples/todoapp/routes"
	"github.com/go-origo/origo/examples/todoapp/todos"
	"github.com/go-origo/origo/examples/todoapp/ui"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

func TestPlaygroundUI(t *testing.T) {
	a, err := newApp(auth.Config{FindUser: config.FindUser}, origo.Config{
		Channels: []core.Channel{
			web.New(web.Config{
				Title:      "Todos",
				Version:    "test",
				Docs:       &web.DocsConfig{},
				Middleware: []func(http.Handler) http.Handler{ui.Middleware},
			}),
			cli.New(cli.Config{Out: io.Discard}),
			mcp.New(mcp.Config{Path: "/mcp", Name: "todoapp", Version: "test"}),
			cron.New(cron.Config{}),
			ws.New(ws.Config{}),
		},
	}, func(a *app.App) {
		routes.Register(a, &todos.Service{})
	})
	if err != nil {
		t.Fatal(err)
	}

	h, err := web.Handler(a)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("GET /", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Fatalf("Content-Type = %q, want text/html prefix", ct)
		}
		body := rec.Body.String()
		for _, want := range []string{"/v1/todos", "/v1/release", "/v1/ops/status", "/v1/admin/sweep", "/mcp", "/openapi.json", "X-Command", "X-Channel"} {
			if !strings.Contains(body, want) {
				t.Errorf("GET / body missing %q", want)
			}
		}
	})

	t.Run("HEAD /", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Fatalf("Content-Type = %q, want text/html prefix", ct)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("HEAD / wrote %d bytes, want 0", rec.Body.Len())
		}
	})

	t.Run("POST / passes through", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusNotFound)
		}
		if ct := rec.Header().Get("Content-Type"); strings.HasPrefix(ct, "text/html") {
			t.Errorf("POST / unexpectedly returned HTML Content-Type %q", ct)
		}
	})

	t.Run("GET /v1/todos passes through", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/todos", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("Content-Type = %q, want application/json", ct)
		}
		if !strings.Contains(rec.Body.String(), `"for":"everybody"`) {
			t.Errorf("unexpected GET /v1/todos body: %s", rec.Body.String())
		}
	})

	t.Run("GET /docs", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/docs", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Fatalf("Content-Type = %q, want text/html prefix", ct)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "SwaggerUIBundle") || !strings.Contains(body, "/openapi.json") {
			t.Errorf("GET /docs missing Swagger UI or /openapi.json reference")
		}
	})

	t.Run("OpenAPI spec excludes /", func(t *testing.T) {
		spec, err := web.Spec(a)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Paths map[string]any `json:"paths"`
		}
		if err := json.Unmarshal(spec, &doc); err != nil {
			t.Fatal(err)
		}
		if _, exists := doc.Paths["/"]; exists {
			t.Errorf("OpenAPI spec unexpectedly contains path \"/\"")
		}
		if _, exists := doc.Paths["/v1/todos"]; !exists {
			t.Errorf("OpenAPI spec missing expected path \"/v1/todos\"")
		}
	})
}

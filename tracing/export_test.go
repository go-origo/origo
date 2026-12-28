package tracing_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/web"
)

// collector is an OTLP server that keeps what it gets.
type collector struct {
	*httptest.Server
	mu      sync.Mutex
	path    string
	header  http.Header
	raw     bytes.Buffer
	service string
	spans   []*tracepb.Span
}

func newCollector(t *testing.T) *collector {
	c := &collector{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req coltracepb.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			t.Errorf("the export is no OTLP request: %v", err)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.path, c.header = r.URL.Path, r.Header
		c.raw.Write(body)
		for _, rs := range req.ResourceSpans {
			for _, a := range rs.Resource.Attributes {
				if a.Key == "service.name" {
					c.service = a.Value.GetStringValue()
				}
			}
			for _, ss := range rs.ScopeSpans {
				c.spans = append(c.spans, ss.Spans...)
			}
		}
	}))
	t.Cleanup(c.Close)
	return c
}

// newApp returns an app of o with its handler. The caller closes it.
func newApp(t *testing.T, o origo.Options[app]) (*app, http.Handler) {
	t.Helper()
	a, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	h, err := web.Handler(a)
	if err != nil {
		t.Fatal(err)
	}
	return a, h
}

func send(h http.Handler) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/orders?token=query-secret", strings.NewReader(`{"email":"input-secret","card":"input-secret"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer header-secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestExport(t *testing.T) {
	c := newCollector(t)
	a, h := newApp(t, newOptions(map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT":       c.URL + "/base/",
		"OTEL_EXPORTER_OTLP_HEADERS":        "authorization=Bearer%20key,x-team=a",
		"OTEL_EXPORTER_OTLP_TRACES_HEADERS": "x-team=b",
	}))
	send(h)
	for _, id := range []string{"4", "5"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/orders/"+id, nil))
	}
	// Close exports the spans that wait for the batch.
	if err := a.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.path != "/base/v1/traces" || c.header.Get("Authorization") != "Bearer key" || c.header.Get("X-Team") != "b" {
		t.Errorf("exported to %s with %v", c.path, c.header)
	}
	if c.service != "shop" {
		t.Errorf("the service is %q, want the name of the app", c.service)
	}
	if len(c.spans) != 11 {
		t.Errorf("%d spans, want 11", len(c.spans))
	}
	if i := bytes.Index(c.raw.Bytes(), []byte("secret")); i >= 0 {
		t.Errorf("the export holds a secret: %q", c.raw.Bytes()[max(0, i-20):i+10])
	}
}

func TestServiceName(t *testing.T) {
	for want, env := range map[string]map[string]string{
		"variable":  {"OTEL_SERVICE_NAME": "variable", "OTEL_RESOURCE_ATTRIBUTES": "service.name=attribute"},
		"attribute": {"OTEL_RESOURCE_ATTRIBUTES": "service.name=attribute"},
		"app":       {"APP_NAME": "app"},
	} {
		c := newCollector(t)
		env = maps.Clone(env)
		env["OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"] = c.URL + "/x"
		a, h := newApp(t, newOptions(env))
		send(h)
		if err := a.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		if c.service != want || c.path != "/x" {
			t.Errorf("the service is %q at %s, want %q at /x", c.service, c.path, want)
		}
	}
}

func TestSampling(t *testing.T) {
	const sampled, dropped = "00-" + callerTrace + "-" + callerSpan + "-01", "00-" + callerTrace + "-" + callerSpan + "-00"
	for _, tt := range []struct {
		sampler, ratio, parent string
		want                   int
	}{
		{"", "", "", 2},
		{"", "", dropped, 0},
		{"parentbased_traceidratio", "0", "", 0},
		{"parentbased_traceidratio", "0", sampled, 2},
		{"traceidratio", "0", sampled, 0},
		{"always_on", "", dropped, 2},
		{"always_off", "", sampled, 0},
	} {
		c := newCollector(t)
		a, h := newApp(t, newOptions(map[string]string{
			"OTEL_EXPORTER_OTLP_ENDPOINT": c.URL,
			"OTEL_TRACES_SAMPLER":         tt.sampler,
			"OTEL_TRACES_SAMPLER_ARG":     tt.ratio,
		}))
		r := httptest.NewRequest(http.MethodGet, "/orders/6", nil)
		r.Header.Set("Traceparent", tt.parent)
		h.ServeHTTP(httptest.NewRecorder(), r)
		if err := a.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(c.spans) != tt.want {
			t.Errorf("%+v: %d spans", tt, len(c.spans))
		}
	}
}

// captureLog returns what log/slog writes during the test. The test must not run
// in parallel.
func captureLog(t *testing.T) func() string {
	var mu sync.Mutex
	var out bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return out.Write(p)
	}), nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return out.String()
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestCollectorDown(t *testing.T) {
	refused := httptest.NewServer(nil)
	refused.Close()
	hang := make(chan struct{})
	hanging := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-hang }))
	t.Cleanup(func() { close(hang); hanging.Close() })
	denying := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "bad key body-secret", http.StatusUnauthorized)
	}))
	t.Cleanup(denying.Close)
	partial := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		body, _ := proto.Marshal(&coltracepb.ExportTraceServiceResponse{PartialSuccess: &coltracepb.ExportTracePartialSuccess{
			RejectedSpans: 3, ErrorMessage: "rejected for key body-secret"}})
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(body)
	}))
	t.Cleanup(partial.Close)
	garbled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{body-secret}")
	}))
	t.Cleanup(garbled.Close)
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // else the client can fail on its write, before it reads the answer
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = io.WriteString(conn, "answer-secret\r\n\r\n")
		_ = conn.Close()
	}))
	t.Cleanup(foreign.Close)

	for name, tt := range map[string]struct{ url, reason string }{
		"refused": {refused.URL, "context deadline exceeded"},
		"hanging": {hanging.URL, "context deadline exceeded"},
		"denying": {denying.URL, `error="traces export: HTTP 401 Unauthorized"`},
		"partial": {partial.URL, `error="the collector rejected 3 of the spans"`},
		"garbled": {garbled.URL, `error="traces export"`},
		"foreign": {foreign.URL, `error="net/http: HTTP/1.x transport connection broken: malformed HTTP response"`},
	} {
		t.Run(name, func(t *testing.T) {
			logged := captureLog(t)
			a, h := newApp(t, newOptions(map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": tt.url + "/path-secret"}))
			began := time.Now()
			for range 600 { // more than a batch, so that it is exported at once
				if w := send(h); w.Code != http.StatusOK {
					t.Fatalf("a request answers %d", w.Code)
				}
			}
			if took := time.Since(began); took > 5*time.Second {
				t.Errorf("the requests took %v", took)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			if err := a.Close(ctx); err != nil {
				t.Errorf("Close failed: %v", err)
			}
			out := logged()
			if strings.Count(out, "tracing: ") != 1 || !strings.Contains(out, tt.reason) {
				t.Errorf("logged %q, want one line with %q", out, tt.reason)
			}
			if strings.Contains(out, "secret") {
				t.Errorf("the log holds a secret: %s", out)
			}
		})
	}
}

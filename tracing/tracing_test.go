package tracing_test

import (
	"testing"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/go-origo/origo"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/tracing"
	"github.com/go-origo/origo/tracing/tracingtest"
)

const placeName = "tracing_test.orders.place"

func place(c *origotest.Client) {
	c.HTTP("POST /orders", origotest.JSON(order{Email: "input-secret", Card: "input-secret"})).OK()
}

func spanNamed(t *testing.T, f *tracingtest.Fake, name string) sdktrace.ReadOnlySpan {
	t.Helper()
	for _, s := range f.Spans() {
		if s.Name() == name {
			return s
		}
	}
	tracingtest.AssertSpan(t, f, name)
	return nil
}

func TestSpansNest(t *testing.T) {
	o, spans := tracingtest.Isolate(newOptions(nil))
	place(origotest.New(t, o))

	tracingtest.AssertSpan(t, spans, "charge card", "order", 42)
	tracingtest.AssertSpan(t, spans, "POST /orders", "http.request.method", "POST", "http.route", "/orders", "http.response.status_code", 200)
	tracingtest.AssertSpan(t, spans, "INSERT orders", "db.system.name", "postgresql", "db.operation.name", "INSERT",
		"db.collection.name", "orders", "db.query.text", `INSERT INTO "orders" ("email") VALUES ($1)`)
	tracingtest.AssertSpan(t, spans, "UPDATE products", "db.query.text", "UPDATE products SET seen = seen + ? WHERE sku = ?")

	all := spans.Spans()
	if len(all) != 6 {
		t.Errorf("%d spans, want 6", len(all))
	}
	names := map[trace.SpanID]string{}
	for _, s := range all {
		names[s.SpanContext().SpanID()] = s.Name()
		if s.Status().Code == codes.Error {
			t.Errorf("%s failed: %s", s.Name(), s.Status().Description)
		}
	}
	for child, parent := range map[string]string{
		"POST /orders":       "",
		placeName:            "POST /orders",
		"INSERT orders":      placeName,
		"charge card":        placeName,
		"tracing_test.price": placeName,
		"UPDATE products":    "tracing_test.price",
	} {
		if got := names[spanNamed(t, spans, child).Parent().SpanID()]; got != parent {
			t.Errorf("the parent of %q is %q, want %q", child, got, parent)
		}
	}
	if got := spanNamed(t, spans, "INSERT orders").SpanKind(); got != trace.SpanKindClient {
		t.Errorf("a statement is a %v span", got)
	}
	if got := spanNamed(t, spans, "POST /orders").SpanKind(); got != trace.SpanKindServer {
		t.Errorf("a request is a %v span", got)
	}
}

func TestFailures(t *testing.T) {
	o, spans := tracingtest.Isolate(newOptions(nil))
	c := origotest.New(t, o)
	for _, tt := range []struct {
		id             string
		status         int
		class, message string // of the command, "" when it did not fail
	}{
		{"1", 404, "", ""},
		{"2", 503, "tracing_test.gatewayDown", "tracing_test.gatewayDown"},
		{"3", 500, "_OTHER", "no carrier is configured"},
		{"4", 500, "*json.SemanticError", "*json.SemanticError"},
		{"5", 500, "23503", "database error 23503"},
		{"6", 204, "", ""},
		{"8", 500, "23505", "database error 23505"},
	} {
		before := len(spans.Spans())
		c.HTTP("GET /orders/" + tt.id).Status(tt.status)
		all := spans.Spans()[before:]
		request, command := all[len(all)-1], all[len(all)-2]

		want := sdktrace.Status{}
		if tt.class != "" {
			want = sdktrace.Status{Code: codes.Error, Description: tt.message}
		}
		if got := command.Status(); got != want {
			t.Errorf("order %s: the command has %v, want %v", tt.id, got, want)
		}
		if failed := request.Status().Code == codes.Error; failed != (tt.status >= 500) {
			t.Errorf("order %s: the request has %v", tt.id, request.Status())
		}
		if request.Name() != "GET /orders/{id}" {
			t.Errorf("order %s: the request is named %q", tt.id, request.Name())
		}
		class := ""
		for _, a := range command.Attributes() {
			if a.Key == "error.type" {
				class = a.Value.AsString()
			}
		}
		if class != tt.class {
			t.Errorf("order %s: error.type is %q, want %q", tt.id, class, tt.class)
		}
	}
}

const (
	callerTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	callerSpan  = "00f067aa0ba902b7"
)

func TestIncomingTrace(t *testing.T) {
	for _, ignore := range []bool{false, true} {
		o := newOptions(nil)
		configure := o.Configure
		o.Configure = func(cfg *origo.Config, env *origo.Env) {
			configure(cfg, env)
			origo.Section[tracing.Config](cfg).IgnoreIncomingTraces = ignore
		}
		o, spans := tracingtest.Isolate(o)
		c := origotest.New(t, o)
		c.HTTP("GET /orders/6", origotest.Header("traceparent", "00-"+callerTrace+"-"+callerSpan+"-01"),
			origotest.Header("tracestate", "vendor=1")).Status(204)
		c.HTTP("GET /orders/7", origotest.Header("traceparent", "not a trace")).Status(204)

		s := spanNamed(t, spans, "GET /orders/{id}")
		continued := s.SpanContext().TraceID().String() == callerTrace && s.Parent().SpanID().String() == callerSpan &&
			s.SpanContext().TraceState().Get("vendor") == "1"
		if continued == ignore || ignore && s.Parent().IsValid() {
			t.Errorf("IgnoreIncomingTraces %t: the parent is %v", ignore, s.Parent())
		}
		all := spans.Spans()
		if last := all[len(all)-1]; last.Parent().IsValid() || !last.SpanContext().IsValid() {
			t.Errorf("an invalid header gives the parent %v", last.Parent())
		}
	}
}

func TestStartWithoutTraces(t *testing.T) {
	ctx, span := tracing.Start(t.Context(), "outside an app", "key")
	span.End()
	if ctx != t.Context() || span.SpanContext().IsValid() {
		t.Error("Start recorded a span outside an app")
	}
	place(origotest.New(t, newOptions(nil))) // charge calls Start
}

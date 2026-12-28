// Package tracing records what an origo app does as OpenTelemetry traces: each
// HTTP request, the commands it runs and their SQL statements, with how long
// each took. Importing the package is all an app does to use it:
//
//	import _ "github.com/go-origo/origo/tracing"
//
// Nothing is recorded, and nothing costs time, until the environment says where
// the traces go. On your machine, print them to the terminal:
//
//	OTEL_TRACES_EXPORTER=console
//
//	POST /orders 201     18.2ms
//	  orders.Place       17.1ms
//	    INSERT orders     2.0ms
//	    charge card      12.0ms
//
// A span without its End is shown there as "not ended".
//
// In production, send them by OTLP over HTTP to an OpenTelemetry collector or any
// service that accepts OTLP, such as Grafana, Sentry or Honeycomb:
//
//	OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.example.com
//	OTEL_EXPORTER_OTLP_HEADERS=authorization=Bearer ...
//
// Jaeger shows the same traces locally, without an account:
//
//	docker run --rm -p 4318:4318 -p 16686:16686 jaegertracing/jaeger
//	OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318
//
// # Your own spans
//
// Start adds a span around code of your own. Statements and commands that run
// with the context it returns are its children:
//
//	ctx, span := tracing.Start(ctx, "charge card", "order", order.ID)
//	defer span.End()
//
// To continue the trace in a service you call, send it the trace context:
//
//	propagation.TraceContext{}.Inject(ctx, propagation.HeaderCarrier(req.Header))
//
// # What is traced
//
//   - An HTTP request is named after its method and route pattern, such as
//     "GET /orders/{id}", never after its path. It failed when its status is 5xx.
//   - A command is named after its function, such as "orders.Place", on every
//     channel and when another command calls it. It failed when its error is an
//     internal or unavailable one: a not_found is an answer, not a failure.
//   - A statement is named after its operation and table, such as "SELECT orders".
//     It is recorded only inside another span.
//
// A call on a WebSocket connection, a queued job and a cron job each start a trace
// of their own. An HTTP or gRPC request with a W3C traceparent header continues
// the trace of its caller, which also decides whether it is kept. For a service that
// is open to the internet, turn that off with OTEL_IGNORE_INCOMING_TRACES=true:
// deploy:check warns until the variable is set.
//
// # What leaves the app
//
// Spans never hold bound SQL values, input, headers or paths, and the literals and
// comments of a statement are left out of its text. A failed span has the class of
// its error: the SQLSTATE of a database error, or the Go type of any other. Only
// an error made of nothing but errors.New and fmt.Errorf texts keeps its message.
// Keep secrets and personal data out of those texts, as out of the attributes you
// give Start, and wrap an error with %w: %v copies its text, with a URL or a value
// that it quotes, into yours. The few libraries that build their errors with
// fmt.Errorf are exported in the same way, such as a failed Scan of database/sql.
//
// # Environment
//
// The names are OpenTelemetry's own. With origo.Options.EnvPrefix, these take the
// prefix, as every variable of the app does:
//
//   - OTEL_TRACES_EXPORTER: otlp (the default), console or none.
//   - OTEL_EXPORTER_OTLP_ENDPOINT: the base URL, to which /v1/traces is added.
//     OTEL_EXPORTER_OTLP_TRACES_ENDPOINT is the full URL instead.
//   - OTEL_EXPORTER_OTLP_HEADERS and OTEL_EXPORTER_OTLP_TRACES_HEADERS: headers of
//     each export, as key=value,key=value with percent-encoding.
//   - OTEL_SERVICE_NAME: the name the traces are grouped under; APP_NAME by default.
//   - OTEL_RESOURCE_ATTRIBUTES: more attributes of the service, in the same form.
//   - OTEL_TRACES_SAMPLER and OTEL_TRACES_SAMPLER_ARG: which traces to keep, all by
//     default. parentbased_traceidratio with 0.1 keeps one in ten.
//   - OTEL_SDK_DISABLED: true records nothing.
//
// Two more are origo's:
//
//   - OTEL_IGNORE_INCOMING_TRACES: true starts a new trace for each request.
//   - OTEL_SHUTDOWN_TIMEOUT: how long the app waits for the last spans as it stops.
//
// The other standard variables, such as OTEL_EXPORTER_OTLP_TIMEOUT or
// OTEL_BSP_MAX_QUEUE_SIZE, are read by OpenTelemetry itself, without a prefix and only
// from the process environment: the .env file may hold them, but they do nothing
// there. OTLP over gRPC (OTEL_EXPORTER_OTLP_PROTOCOL=grpc) is not supported: use the
// HTTP port of the collector, usually 4318.
//
// Traces are exported in the background, so a collector that is slow or down never
// slows a request. A failed export drops its spans and logs a warning, at most one a
// minute. A collector that is too slow for the traffic drops spans without a warning,
// once OTEL_BSP_MAX_QUEUE_SIZE of them (2048 by default) wait: raise it, or keep fewer
// traces with OTEL_TRACES_SAMPLER. When the app stops, it waits up to 5 seconds for
// the last spans, and 1 second after a CLI command.
//
// Tests check spans with origo/tracing/tracingtest.
package tracing

import (
	"context"

	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/internal/observe"
	"github.com/go-origo/origo/tracing/internal/attr"
)

// The module is named after its variables, which are OpenTelemetry's: OTEL_*.
var module = origo.Register(origo.Module[Config, *state]{
	Name:     "otel",
	Default:  Config{Exporter: OTLP, Sampler: "parentbased_always_on", SamplerRatio: 1},
	Env:      readEnv,
	Validate: validate,
	Start:    start,
	Stop:     func(ctx context.Context, s *state) error { s.stop(ctx); return nil },
	Deploy:   deploy,
	Describe: func(s *state) string { return s.about },
	Observe: func(s *state) observe.Observer {
		if !s.on {
			return nil
		}
		return s
	},
})

// Span is OpenTelemetry's span, as Start returns it.
type Span = trace.Span

// Start starts a span of your own and returns the context to run its work with.
// Call span.End when the work is done:
//
//	ctx, span := tracing.Start(ctx, "charge card", "order", order.ID)
//	defer span.End()
//
// It is a child of the span of ctx, or else starts a new trace. args are
// attributes in the form of log/slog, a key and its value or an slog.Attr, or
// OpenTelemetry's attribute.KeyValue. They are exported as they are. To mark the
// span as failed, use span.SetStatus(codes.Error, "declined").
//
// When the app records no traces, or ctx is not from an app, it returns ctx itself
// and a span that does nothing.
func Start(ctx context.Context, name string, args ...any) (context.Context, Span) {
	s, err := module.From(ctx)
	if err != nil || !s.on {
		return ctx, noop.Span{}
	}
	return s.tracerFor(ctx).Start(ctx, name, trace.WithAttributes(attr.Of(args...)...))
}

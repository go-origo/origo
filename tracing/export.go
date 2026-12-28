package tracing

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/go-origo/origo"
)

// scope names origo as the source of the spans.
const scope = "github.com/go-origo/origo/tracing"

// What bounds the export of the last spans when the app stops, without a
// Config.ShutdownTimeout. A collector that is down must not hold up a script that runs
// commands of the app one after the other.
const (
	stopTimeout    = 5 * time.Second
	cliStopTimeout = time.Second
)

var samplers = map[string]func(ratio float64) sdktrace.Sampler{
	"always_on":    func(float64) sdktrace.Sampler { return sdktrace.AlwaysSample() },
	"always_off":   func(float64) sdktrace.Sampler { return sdktrace.NeverSample() },
	"traceidratio": sdktrace.TraceIDRatioBased,
}

// state is the module's state and the app's observer.
type state struct {
	cfg   Config
	on    bool
	about string
	// output is the exporter or the console.
	output sdktrace.TracerProviderOption
	warn   *warner
	// serves is set once the app has done anything else than run a CLI command.
	serves atomic.Bool

	// open runs at the first span, since the name of the app is known only then.
	open     sync.Once
	tracer   trace.Tracer
	shutdown func(context.Context) error // nil without a provider to stop
}

func start(cfg Config) (*state, error) {
	s := &state{cfg: cfg, on: cfg.exports(), about: "off", tracer: noop.Tracer{}, warn: &warner{}}
	switch {
	case !s.on:
	case cfg.Provider != nil:
		s.about = "own provider"
		s.use(cfg.Provider)
		s.open.Do(func() {})
	case cfg.Exporter == Console:
		s.about = Console
		s.output = sdktrace.WithSpanProcessor(newConsole(os.Stderr))
	default:
		exporter, err := otlptracehttp.New(context.Background(),
			otlptracehttp.WithEndpointURL(cfg.Endpoint), otlptracehttp.WithHeaders(cfg.Headers))
		if err != nil {
			return nil, err
		}
		if u, err := url.Parse(cfg.Endpoint); err == nil {
			s.about = "otlp to " + u.Host
		}
		s.output = sdktrace.WithBatcher(loggedExporter{exporter, s.warn})
	}
	return s, nil
}

func (s *state) use(p trace.TracerProvider) {
	s.tracer = p.Tracer(scope)
	if p, ok := p.(interface{ Shutdown(context.Context) error }); ok {
		s.shutdown = p.Shutdown
	}
}

// tracerFor returns the tracer of the app that ctx belongs to.
func (s *state) tracerFor(ctx context.Context) trace.Tracer {
	s.open.Do(func() {
		sampler := samplers[strings.TrimPrefix(s.cfg.Sampler, "parentbased_")](s.cfg.SamplerRatio)
		if strings.HasPrefix(s.cfg.Sampler, "parentbased_") {
			sampler = sdktrace.ParentBased(sampler)
		}
		app, _ := origo.AppOf(ctx)
		s.use(sdktrace.NewTracerProvider(s.output, sdktrace.WithSampler(sampler), sdktrace.WithResource(service(s.cfg, app.Name))))
	})
	return s.tracer
}

// service describes the app to the tracing tool.
func service(cfg Config, app string) *resource.Resource {
	attrs := make([]attribute.KeyValue, 0, len(cfg.ResourceAttributes)+1)
	for k, v := range cfg.ResourceAttributes {
		attrs = append(attrs, attribute.String(k, v))
	}
	if name := cmp.Or(cfg.ServiceName, cfg.ResourceAttributes["service.name"], app); name != "" {
		attrs = append(attrs, attribute.String("service.name", name))
	}
	own := resource.NewSchemaless(attrs...)
	merged, err := resource.Merge(resource.Default(), own)
	if err != nil {
		return own
	}
	return merged
}

// stop exports the spans still waiting. A collector that is down is no failure of
// the app, so it only logs.
func (s *state) stop(ctx context.Context) {
	s.open.Do(func() {}) // no span starts after this
	if s.shutdown == nil {
		return
	}
	timeout := s.cfg.ShutdownTimeout
	switch {
	case timeout > 0:
	case s.serves.Load():
		timeout = stopTimeout
	default:
		timeout = cliStopTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := s.shutdown(ctx); err != nil {
		s.warn.log("tracing: the app stopped before its last spans were exported", err)
	}
}

// loggedExporter logs a failed export and drops its spans.
type loggedExporter struct {
	sdktrace.SpanExporter
	warn *warner
}

func (e loggedExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if err := e.SpanExporter.ExportSpans(ctx, spans); err != nil {
		e.warn.log("tracing: spans could not be exported", err)
	}
	return nil
}

// warner logs at most one line a minute.
type warner struct {
	mu   sync.Mutex
	last time.Time
}

func (w *warner) log(msg string, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.last.IsZero() && time.Since(w.last) < time.Minute {
		return
	}
	w.last = time.Now()
	slog.Warn(msg, "error", reason(err))
}

// partialSuccess is the error of an export that the collector accepted in part. Its
// message is the collector's own.
var partialSuccess = regexp.MustCompile(`(?s)^traces export: OTLP partial success: .* \((\d+) spans rejected\)`)

// reason is the message of an export error without the URL and without any text that
// the collector sent, since either can hold a key.
func reason(err error) string {
	msg := err.Error()
	if m := partialSuccess.FindStringSubmatch(msg); m != nil {
		return "the collector rejected " + m[1] + " of the spans"
	}
	if e, ok := errors.AsType[*url.Error](err); ok {
		msg = e.Err.Error()
	}
	msg, _, _ = strings.Cut(msg, "body: ")
	if before, after, ok := strings.Cut(msg, "failed to send to "); ok {
		_, status, _ := strings.Cut(after, ": ")
		status, _, _ = strings.Cut(status, " ") // the words after the code are the collector's
		code, _ := strconv.Atoi(status)
		return before + "HTTP " + status + " " + http.StatusText(code)
	}
	msg, _, _ = strings.Cut(msg, "proto:") // quotes an answer that it cannot decode
	msg, _, _ = strings.Cut(msg, `"`)
	return strings.TrimRight(msg, " (:")
}

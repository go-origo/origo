// Package tracingtest records the spans of an app under test in memory:
//
//	o, spans := tracingtest.Isolate(bootstrap.Options())
//	c := origotest.New(t, o)
//	c.HTTP("POST /orders", origotest.JSON(in)).OK()
//	tracingtest.AssertSpan(t, spans, "charge card", "order", 42)
package tracingtest

import (
	"slices"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/tracing"
	"github.com/go-origo/origo/tracing/internal/attr"
)

// Fake holds the spans of an app.
type Fake struct{ rec *tracetest.SpanRecorder }

// Isolate records every span of the app instead of exporting it, whatever the
// OTEL_* variables and its own configuration say.
func Isolate[S any](o origo.Options[S]) (origo.Options[S], *Fake) {
	f := &Fake{tracetest.NewSpanRecorder()}
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		origo.Section[tracing.Config](cfg).Provider = sdktrace.NewTracerProvider(
			sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(f.rec))
	}
	return o, f
}

// Spans returns the spans that ended, in that order: children before their parent.
func (f *Fake) Spans() []sdktrace.ReadOnlySpan { return f.rec.Ended() }

// AssertSpan fails when no span with this name ended that has all of attrs, which
// are in the form that tracing.Start takes.
func AssertSpan(t testing.TB, f *Fake, name string, attrs ...any) {
	t.Helper()
	want := attr.Of(attrs...)
	var got strings.Builder
	for _, s := range f.Spans() {
		missing := false
		for _, a := range want {
			missing = missing || !slices.Contains(s.Attributes(), a)
		}
		if s.Name() == name && !missing {
			return
		}
		got.WriteString("\n  " + s.Name())
		for _, a := range s.Attributes() {
			got.WriteString(" " + string(a.Key) + "=" + a.Value.String())
		}
	}
	t.Fatalf("no span %q with %v among:%s", name, attrs, got.String())
}

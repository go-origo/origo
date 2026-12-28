package tracing_test

import (
	"context"
	"log/slog"
	"net/http"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/tracing"
	"github.com/go-origo/origo/web"
)

type discard struct{}

func (discard) ExportSpans(context.Context, []sdktrace.ReadOnlySpan) error { return nil }
func (discard) Shutdown(context.Context) error                             { return nil }

// BenchmarkRequest measures a request with two commands, two statements and a span
// of its own.
func BenchmarkRequest(b *testing.B) {
	old := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	b.Cleanup(func() { slog.SetDefault(old) })
	for _, bb := range []struct {
		name    string
		sampler sdktrace.Sampler
	}{
		{"off", nil},
		{"dropped", sdktrace.NeverSample()},
		{"exported", sdktrace.AlwaysSample()},
	} {
		b.Run(bb.name, func(b *testing.B) {
			o := newOptions(nil)
			if configure := o.Configure; bb.sampler != nil {
				o.Configure = func(cfg *origo.Config, env *origo.Env) {
					configure(cfg, env)
					origo.Section[tracing.Config](cfg).Provider = sdktrace.NewTracerProvider(
						sdktrace.WithSampler(bb.sampler), sdktrace.WithBatcher(discard{}))
				}
			}
			a, err := origo.New(o)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = a.Close(context.Background()) })
			h, err := web.Handler(a)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if w := send(h); w.Code != http.StatusOK {
					b.Fatal(w.Code)
				}
			}
		})
	}
}

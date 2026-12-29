package tracingtest_test

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/tracing"
	"github.com/go-origo/origo/tracing/tracingtest"
)

type app struct{ core.Core[app] }

// failing records a failed assertion.
type failing struct {
	testing.TB
	message string
}

func (f *failing) Helper()                   {}
func (f *failing) Fatalf(s string, a ...any) { f.message = fmt.Sprintf(s, a...) }

func TestAssertSpan(t *testing.T) {
	var cmd *core.Command[core.NoInput, core.NoOutput]
	o, spans := tracingtest.Isolate(origo.Options[app]{
		// Neither exporter runs, and nothing is sampled away.
		Env: origo.NewEnv(map[string]string{"OTEL_TRACES_EXPORTER": "none", "OTEL_TRACES_SAMPLER": "always_off"}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[tracing.Config](cfg).ServiceName = "shop"
		},
		Register: func(a *app) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				_, span := tracing.Start(ctx, "charge card", "order", 42, slog.Bool("paid", true),
					attribute.StringSlice("tags", []string{"a"}), "ratio", 0.5, "attempt", uint64(2), "lonely")
				span.End()
				return core.NoOutput{}, nil
			})
		},
	})
	a, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(t.Context()); err != nil {
		t.Fatal(err)
	}

	tracingtest.AssertSpan(t, spans, "charge card")
	tracingtest.AssertSpan(t, spans, "charge card", "paid", true, "order", int64(42), "tags", []string{"a"}, "ratio", 0.5, "attempt", 2, "!BADKEY", "lonely")
	for _, tt := range []struct {
		name  string
		attrs []any
	}{
		{"charge", nil},
		{"charge card", []any{"order", 43}},
		{"charge card", []any{"order", "42"}},
	} {
		f := &failing{TB: t}
		tracingtest.AssertSpan(f, spans, tt.name, tt.attrs...)
		if !strings.Contains(f.message, "charge card order=42 paid=true") {
			t.Errorf("%s %v: got %q", tt.name, tt.attrs, f.message)
		}
	}
}

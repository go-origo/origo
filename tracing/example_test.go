package tracing_test

import (
	"context"
	"net/http"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"

	"github.com/go-origo/origo/tracing"
)

// A span around a call to another service, which continues the trace.
func ExampleStart() {
	charge := func(ctx context.Context, order int) error {
		ctx, span := tracing.Start(ctx, "charge card", "order", order)
		defer span.End()

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://gateway.example.com/charges", http.NoBody)
		if err != nil {
			return err
		}
		propagation.TraceContext{}.Inject(ctx, propagation.HeaderCarrier(req.Header))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			span.SetStatus(codes.Error, "the gateway is down")
			return err
		}
		return resp.Body.Close()
	}
	_ = charge
}

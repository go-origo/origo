package main

import (
	"context"
	"fmt"
	"math"
	"net"
	"net/http"
	"runtime"
	"runtime/metrics"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

func listenMetrics(ctx context.Context, addr string) (*http.Server, net.Listener, error) {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("metrics listener: %w", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", writeMetrics)
	mux.HandleFunc("GET /metrics/gc", writeMetrics)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(listener) }()
	return server, listener, nil
}

func writeMetrics(w http.ResponseWriter, _ *http.Request) {
	samples := []metrics.Sample{
		{Name: "/gc/heap/allocs:bytes"}, {Name: "/gc/heap/allocs:objects"},
		{Name: "/memory/classes/heap/objects:bytes"}, {Name: "/sched/goroutines:goroutines"},
		{Name: "/gc/cycles/total:gc-cycles"}, {Name: "/sched/pauses/total/gc:seconds"},
		{Name: "/cpu/classes/gc/total:cpu-seconds"}, {Name: "/cpu/classes/total:cpu-seconds"},
	}
	metrics.Read(samples)
	values := make(map[string]any, len(samples)+1)
	values["gomaxprocs"] = runtime.GOMAXPROCS(0)
	for _, sample := range samples {
		switch sample.Value.Kind() {
		case metrics.KindUint64:
			values[sample.Name] = sample.Value.Uint64()
		case metrics.KindFloat64:
			values[sample.Name] = sample.Value.Float64()
		case metrics.KindFloat64Histogram:
			histogram := sample.Value.Float64Histogram()
			// The outer boundaries are infinities, which JSON cannot represent.
			bounds := make([]*float64, len(histogram.Buckets))
			for i, bound := range histogram.Buckets {
				if !math.IsInf(bound, 0) {
					bounds[i] = &histogram.Buckets[i]
				}
			}
			values[sample.Name] = map[string]any{"bounds": bounds, "counts": histogram.Counts}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = channel.MarshalJSONWrite(w, values)
}

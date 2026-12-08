package main

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"math"
	"slices"
	"strconv"
)

type ohaRun struct {
	rps         float64
	totalSec    float64
	requests    uint64
	errors      uint64
	latency     latency
	percentiles []percentile
	histogram   []bucket
}

func parseOha(data []byte, expectedStatus int) (ohaRun, error) {
	var raw struct {
		Summary struct {
			Total          float64  `json:"total"`
			Fastest        *float64 `json:"fastest"`
			Average        *float64 `json:"average"`
			Slowest        *float64 `json:"slowest"`
			RequestsPerSec float64  `json:"requestsPerSec"`
		} `json:"summary"`
		LatencyPercentiles     map[string]*float64 `json:"latencyPercentiles"`
		ResponseTimeHistogram  map[string]uint64   `json:"responseTimeHistogram"`
		StatusCodeDistribution map[string]uint64   `json:"statusCodeDistribution"`
		ErrorDistribution      map[string]uint64   `json:"errorDistribution"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return ohaRun{}, fmt.Errorf("decode oha: %w", err)
	}

	result := ohaRun{rps: raw.Summary.RequestsPerSec, totalSec: raw.Summary.Total}
	for _, count := range raw.StatusCodeDistribution {
		result.requests += count
	}
	for _, count := range raw.ErrorDistribution {
		result.requests += count
	}
	expected := raw.StatusCodeDistribution[strconv.Itoa(expectedStatus)]
	if expected == 0 || raw.Summary.Fastest == nil || raw.Summary.Average == nil || raw.Summary.Slowest == nil {
		return ohaRun{}, fmt.Errorf("oha returned no HTTP %d responses (statuses %v, errors %v)", expectedStatus,
			raw.StatusCodeDistribution, raw.ErrorDistribution)
	}
	result.errors = result.requests - expected
	result.latency.Min = *raw.Summary.Fastest * 1000
	result.latency.Mean = *raw.Summary.Average * 1000
	result.latency.Max = *raw.Summary.Slowest * 1000
	for _, p := range []struct {
		key string
		p   float64
		dst *float64
	}{
		{"p50", 50, &result.latency.P50}, {"p75", 75, &result.latency.P75},
		{"p90", 90, &result.latency.P90}, {"p95", 95, &result.latency.P95},
		{"p99", 99, &result.latency.P99}, {"p99.9", 99.9, &result.latency.P999},
		{"p99.99", 99.99, nil},
	} {
		ms := raw.LatencyPercentiles[p.key]
		if ms == nil {
			if p.dst != nil {
				return ohaRun{}, fmt.Errorf("oha omitted required percentile %s", p.key)
			}
			continue
		}
		value := *ms * 1000
		result.percentiles = append(result.percentiles, percentile{P: p.p, Ms: value})
		if p.dst != nil {
			*p.dst = value
		}
	}
	for boundary, count := range raw.ResponseTimeHistogram {
		seconds, err := strconv.ParseFloat(boundary, 64)
		if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
			return ohaRun{}, fmt.Errorf("invalid oha histogram boundary %q", boundary)
		}
		result.histogram = append(result.histogram, bucket{LeMs: seconds * 1000, Count: count})
	}
	slices.SortFunc(result.histogram, func(a, b bucket) int {
		return cmp.Compare(a.LeMs, b.LeMs)
	})
	if len(result.histogram) == 0 {
		return ohaRun{}, fmt.Errorf("oha returned no latency histogram")
	}

	// oha reports RPS stddev but omits latency stddev. Estimate from bucket midpoints.
	var observations uint64
	var squared float64
	lower := result.latency.Min
	for _, b := range result.histogram {
		diff := (lower+b.LeMs)/2 - result.latency.Mean
		squared += diff * diff * float64(b.Count)
		observations += b.Count
		lower = b.LeMs
	}
	if observations > 0 {
		result.latency.Stddev = math.Sqrt(squared / float64(observations))
	}
	return result, nil
}

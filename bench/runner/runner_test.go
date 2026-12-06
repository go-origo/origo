package main

import (
	"bytes"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestParseOha(t *testing.T) {
	fixture, err := os.ReadFile("testdata/oha.json")
	if err != nil {
		t.Fatal(err)
	}
	run, err := parseOha(fixture, 200)
	if err != nil {
		t.Fatal(err)
	}
	if run.requests != 100 || run.errors != 0 || run.rps != 13057.387216817913 ||
		math.Abs(run.latency.P50-0.065303) > 1e-10 || run.latency.Stddev <= 0 ||
		len(run.percentiles) != 7 || run.percentiles[6].P != 99.99 ||
		len(run.histogram) != 11 || run.histogram[0].Count != 1 {
		t.Fatalf("unexpected fixture result: %+v", run)
	}

	fixture = bytes.Replace(fixture, []byte(`"200": 100`), []byte(`"404": 99, "500": 1`), 1)
	fixture = bytes.Replace(fixture, []byte(`"errorDistribution": {}`), []byte(`"errorDistribution": {"connection reset": 2}`), 1)
	run, err = parseOha(fixture, 404)
	if err != nil || run.requests != 102 || run.errors != 3 {
		t.Fatalf("requests=%d errors=%d err=%v", run.requests, run.errors, err)
	}
}

func TestParseGoBench(t *testing.T) {
	input := `goos: linux
pkg: github.com/origo-go/origo/bench/stress
BenchmarkBuildN/commands=10-16     120    1000 ns/op     128 B/op     3 allocs/op
BenchmarkBuildN/commands=10-16     130     800 ns/op      64 B/op     1 allocs/op
PASS
`
	results, err := parseGoBench([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	want := MicroBench{Pkg: "github.com/origo-go/origo/bench/stress", Name: "BuildN/commands=10", Samples: 2,
		NsPerOp: Stat{Min: 800, Mean: 900, Median: 900, Max: 1000, Stddev: 100}, BytesPerOp: 96, AllocsPerOp: 2}
	if len(results) != 1 || results[0] != want {
		t.Fatalf("got %+v, want %+v", results, want)
	}
	points := buildPoints(results)
	if len(points) != 1 || points[0].Commands != 10 || points[0].NsPerOp != 900 {
		t.Fatalf("unexpected build points: %+v", points)
	}
}

func TestAggregateRuns(t *testing.T) {
	runs := []macroRun{
		{ohaRun: ohaRun{rps: 300, requests: 300, errors: 6, latency: latency{P50: 1, P99: 7},
			percentiles: []percentile{{P: 99, Ms: 7}, {P: 50, Ms: 1}}}},
		{ohaRun: ohaRun{rps: 100, requests: 100, errors: 2, latency: latency{P50: 3, P99: 9},
			percentiles: []percentile{{P: 99, Ms: 9}, {P: 50, Ms: 3}}}},
		{ohaRun: ohaRun{rps: 200, requests: 200, errors: 4, latency: latency{P50: 2, P99: 11},
			percentiles: []percentile{{P: 99, Ms: 11}, {P: 50, Ms: 2}, {P: 99.99, Ms: 12}}}},
	}
	var report Scenario
	representative := aggregateRuns(&report, runs)
	if representative.rps != 200 || report.LatencyMs.P99 != 9 || report.LatencySpreadMs.P99.Max != 11 ||
		report.Throughput.RPS.Median != 200 || report.Throughput.TotalRequests != 600 ||
		report.Throughput.ErrorRate != .02 {
		t.Fatalf("unexpected aggregated result: %+v", report)
	}
	if len(report.Percentiles) != 3 || report.Percentiles[0] != (percentile{P: 50, Ms: 2}) ||
		report.Percentiles[2] != (percentile{P: 99.99, Ms: 12}) {
		t.Fatalf("unexpected curve: %+v", report.Percentiles)
	}
}

func TestParseProcStat(t *testing.T) {
	user, sys, err := parseProcStat("99 (stress (name) with spaces) S 1 2 3 4 5 6 7 8 9 10 123 456 0 0")
	if err != nil || user != 123 || sys != 456 {
		t.Fatalf("utime=%d stime=%d err=%v", user, sys, err)
	}
	if _, _, err := parseProcStat("99 (truncated) S 1"); err == nil {
		t.Fatal("accepted a truncated /proc stat")
	}
}

func TestGCPauseDelta(t *testing.T) {
	bounds := []*float64{new(0.0), new(10e-6), new(20e-6), new(40e-6)}
	first := runtimeMetrics{Cycles: 20, CPUSeconds: 100, GCCPUSeconds: 10,
		Pauses: pauseHistogram{Bounds: bounds, Counts: []uint64{20, 7, 4}}}
	last := runtimeMetrics{Cycles: 23, CPUSeconds: 110, GCCPUSeconds: 11,
		Pauses: pauseHistogram{Bounds: bounds, Counts: []uint64{23, 8, 6}}}
	got := gcStats(first, last)
	if got != (gcUsage{Cycles: 3, PauseP50Us: 10, PauseP99Us: 40, PauseMaxUs: 40, CPUFraction: .1}) {
		t.Fatalf("unexpected GC usage: %+v", got)
	}
}

func TestCheckBenchstat(t *testing.T) {
	const input = `
,base,,head,,,
,sec/op,CI,sec/op,CI,vs base,P
"BenchmarkA,small",1,0%,1.16,0%,+16.00%,p=0.049 n=10
BenchmarkB,1,0%,1.40,0%,+40.00%,p=0.050 n=10
geomean,1,,1.11,,+11.00%,

,base,,head,,,
,B/op,CI,B/op,CI,vs base,P
BenchmarkMemory,1,0%,2,0%,+100.00%,p=0.001 n=10
`
	err := checkBenchstat(strings.NewReader(input))
	if err == nil || !strings.Contains(err.Error(), "BenchmarkA,small") || !strings.Contains(err.Error(), "geomean") ||
		strings.Contains(err.Error(), "BenchmarkB") || strings.Contains(err.Error(), "BenchmarkMemory") {
		t.Fatalf("unexpected gate result: %v", err)
	}
	const equalCommon = `
,sec/op,CI,sec/op,CI,vs base,P
BenchmarkCommon,1,0%,1,0%,~,p=1.000 n=10
BenchmarkNew,,,4,0%
geomean,1,,2,,+100.00%,
`
	if err := checkBenchstat(strings.NewReader(equalCommon)); err != nil {
		t.Fatalf("equal common benchmarks failed: %v", err)
	}
}

func TestParseFrameworks(t *testing.T) {
	got, err := parseFrameworks("origo")
	if err != nil || !slices.Equal(got, []string{"origo"}) {
		t.Fatalf("parseFrameworks(origo) = %v, %v", got, err)
	}
	all, err := parseFrameworks("all")
	if err != nil || !slices.Equal(all, allFrameworks) || len(all) != 6 {
		t.Fatalf("parseFrameworks(all) = %v, %v", all, err)
	}
	dedup, err := parseFrameworks("chi, net/http, chi, origo")
	if err != nil || !slices.Equal(dedup, []string{"chi", "net/http", "origo"}) {
		t.Fatalf("parseFrameworks(dedup) = %v, %v", dedup, err)
	}
	for _, invalid := range []string{"", "chi,", "unknown", "fiber"} {
		if _, err := parseFrameworks(invalid); err == nil {
			t.Fatalf("expected error for %q", invalid)
		}
	}
}

func TestParseScalingScenarios(t *testing.T) {
	got, err := parseScalingScenarios("http-get-param")
	if err != nil || !slices.Equal(got, []string{"http-get-param"}) {
		t.Fatalf("parseScalingScenarios(default) = %v, %v", got, err)
	}
	dedup, err := parseScalingScenarios("http-ping, http-get-param, http-ping")
	if err != nil || !slices.Equal(dedup, []string{"http-ping", "http-get-param"}) {
		t.Fatalf("parseScalingScenarios(dedup) = %v, %v", dedup, err)
	}
	for _, invalid := range []string{"", "http-ping,", "unknown", "http-get-param-open"} {
		if _, err := parseScalingScenarios(invalid); err == nil {
			t.Fatalf("expected error for %q", invalid)
		}
	}
}

func TestSupportsWorkload(t *testing.T) {
	httpW := workload{Scenario: Scenario{ID: "http-ping", Channel: "http"}}
	mcpW := workload{Scenario: Scenario{ID: "mcp-tools-call", Channel: "mcp"}}
	for _, fw := range allFrameworks {
		if !supportsWorkload(fw, httpW) {
			t.Fatalf("%s should support http workload", fw)
		}
		wantMCP := fw == "origo"
		if supportsWorkload(fw, mcpW) != wantMCP {
			t.Fatalf("%s MCP support = %v, want %v", fw, !wantMCP, wantMCP)
		}
	}
}

func TestParseMemTotal(t *testing.T) {
	if got, want := parseMemTotal("MemTotal:       32845120 kB\nMemFree: 1234 kB\n"), uint64(32845120)*1024; got != want {
		t.Fatalf("parseMemTotal(valid) = %d, want %d", got, want)
	}
	if got := parseMemTotal("MemFree: 1234 kB\n"); got != 0 {
		t.Fatalf("parseMemTotal(missing) = %d, want 0", got)
	}
	if got := parseMemTotal("MemTotal: not-a-number kB\n"); got != 0 {
		t.Fatalf("parseMemTotal(malformed) = %d, want 0", got)
	}
}

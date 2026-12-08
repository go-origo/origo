package main

import (
	"bytes"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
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
		math.Abs(run.totalSec-0.0076585) > 1e-12 ||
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
pkg: github.com/go-origo/origo/bench/stress
BenchmarkBuildN/commands=10-16     120    1000 ns/op     128 B/op     3 allocs/op
BenchmarkBuildN/commands=10-16     130     800 ns/op      64 B/op     1 allocs/op
PASS
`
	results, err := parseGoBench([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	want := MicroBench{Pkg: "github.com/go-origo/origo/bench/stress", Name: "BuildN/commands=10", Samples: 2,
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
	dedup, err := parseFrameworks("chi, echo, chi, origo")
	if err != nil || !slices.Equal(dedup, []string{"chi", "echo", "origo"}) {
		t.Fatalf("parseFrameworks(dedup) = %v, %v", dedup, err)
	}
	for _, invalid := range []string{"", "chi,", "unknown", "fiber", "net/http"} {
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

func TestResourceStatsCPUElapsedAndTailWindow(t *testing.T) {
	bounds := []*float64{new(0.0), new(10e-6)}
	mkMetrics := func() runtimeMetrics {
		return runtimeMetrics{
			Pauses:     pauseHistogram{Bounds: bounds, Counts: []uint64{0}},
			GOMAXPROCS: 4,
		}
	}
	t0 := time.Unix(1000, 0)

	// 1. Tail tick of 10ms with 20 ticks (0.2s CPU -> 20 cores spike) must be ignored
	// for CoresMax; normal 100ms tick with 20 ticks (2.0 cores) wins CoresMax;
	// CoresAvg uses run.totalSec (0.2s) instead of wall span (0.11s).
	var report Scenario
	run := macroRun{
		ohaRun: ohaRun{requests: 1000, totalSec: 0.2},
		readings: []snapshot{
			{at: t0, userTicks: 0, sysTicks: 0, goMetrics: mkMetrics()},
			{at: t0.Add(100 * time.Millisecond), userTicks: 15, sysTicks: 5, goMetrics: mkMetrics()},
			{at: t0.Add(110 * time.Millisecond), userTicks: 30, sysTicks: 10, goMetrics: mkMetrics()},
		},
	}
	resourceStats(&report, run)
	// Total CPU = (30 + 10) / 100 = 0.4s; totalSec = 0.2s -> CoresAvg = 2.0.
	if math.Abs(report.CPU.CoresAvg-2.0) > 1e-9 {
		t.Fatalf("CoresAvg = %v, want 2.0", report.CPU.CoresAvg)
	}
	// Only the 100ms interval (0.2s / 0.1s = 2.0 cores) qualifies for CoresMax;
	// the 10ms tail interval (0.2s / 0.01s = 20 cores) is ignored.
	if math.Abs(report.CPU.CoresMax-2.0) > 1e-9 {
		t.Fatalf("CoresMax = %v, want 2.0 (tail tick < 50ms must be ignored)", report.CPU.CoresMax)
	}

	// 2. When all intervals are < 50ms, CoresMax falls back to CoresAvg.
	var shortReport Scenario
	shortRun := macroRun{
		ohaRun: ohaRun{requests: 100, totalSec: 0.04},
		readings: []snapshot{
			{at: t0, userTicks: 0, sysTicks: 0, goMetrics: mkMetrics()},
			{at: t0.Add(20 * time.Millisecond), userTicks: 4, sysTicks: 0, goMetrics: mkMetrics()},
		},
	}
	resourceStats(&shortReport, shortRun)
	if math.Abs(shortReport.CPU.CoresAvg-1.0) > 1e-9 || math.Abs(shortReport.CPU.CoresMax-1.0) > 1e-9 {
		t.Fatalf("short run CoresAvg=%v CoresMax=%v, want 1.0/1.0", shortReport.CPU.CoresAvg, shortReport.CPU.CoresMax)
	}
}

func TestOpenLoadFractionAndCalibration(t *testing.T) {
	for _, valid := range []float64{0, 0.01, 0.5, 0.7, 0.99} {
		if err := validateOpenLoadFraction(valid); err != nil {
			t.Fatalf("validateOpenLoadFraction(%v) unexpected error: %v", valid, err)
		}
	}
	for _, invalid := range []float64{-0.1, 1.0, 1.5, math.NaN(), math.Inf(1), math.Inf(-1)} {
		if err := validateOpenLoadFraction(invalid); err == nil {
			t.Fatalf("validateOpenLoadFraction(%v) expected error", invalid)
		}
	}

	if got := calibrateOpenLoadRate(0.7, 10000); got != 7000 {
		t.Fatalf("calibrateOpenLoadRate(0.7, 10000) = %d, want 7000", got)
	}
	if got := calibrateOpenLoadRate(0.01, 10); got != 1 {
		t.Fatalf("calibrateOpenLoadRate(0.01, 10) = %d, want 1", got)
	}

	cases := workloads(0)
	measured := []Scenario{
		{ID: "http-get-param", Framework: "chi", Mode: "closed", Throughput: throughput{RPS: Stat{Median: 50000}}},
		{ID: "http-get-param", Framework: "origo", Mode: "closed", Throughput: throughput{RPS: Stat{Median: 40000}}},
		{ID: "http-post-json", Framework: "origo", Mode: "closed", Throughput: throughput{RPS: Stat{Median: 20000}}},
	}
	// Prefers origo as calibration reference even when not first.
	calibrated := calibratedOpenLoadWorkloads(cases, measured, []string{"chi", "origo"}, 0.7)
	if len(calibrated) != 4 {
		t.Fatalf("len(calibrated) = %d, want 4", len(calibrated))
	}
	if calibrated[0].ID != "http-get-param-open-load" || calibrated[0].Framework != "chi" || calibrated[0].Mode != "open" || calibrated[0].RateQPS != 28000 {
		t.Fatalf("calibrated[0] = %+v", calibrated[0])
	}
	if calibrated[1].ID != "http-get-param-open-load" || calibrated[1].Framework != "origo" || calibrated[1].RateQPS != 28000 {
		t.Fatalf("calibrated[1] = %+v", calibrated[1])
	}
	if calibrated[2].ID != "http-post-json-open-load" || calibrated[2].Framework != "chi" || calibrated[2].RateQPS != 14000 {
		t.Fatalf("calibrated[2] = %+v", calibrated[2])
	}
	if calibrated[3].ID != "http-post-json-open-load" || calibrated[3].Framework != "origo" || calibrated[3].RateQPS != 14000 {
		t.Fatalf("calibrated[3] = %+v", calibrated[3])
	}

	// Falls back to first framework when origo is absent.
	chiOnly := calibratedOpenLoadWorkloads(cases, measured, []string{"chi"}, 0.5)
	if len(chiOnly) != 1 || chiOnly[0].ID != "http-get-param-open-load" || chiOnly[0].RateQPS != 25000 {
		t.Fatalf("chiOnly = %+v", chiOnly)
	}
}

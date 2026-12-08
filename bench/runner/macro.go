package main

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

type workload struct {
	Scenario
	body   string
	status int
}

func workloads(rate int) []workload {
	const job = `{"name":"alpha","delay":"25ms","priority":3}`
	cases := []workload{
		{Scenario: Scenario{ID: "http-ping", Title: "HTTP ping", Method: http.MethodGet, Path: "/ping"}, status: 200},
		{Scenario: Scenario{ID: "http-get-param", Title: "HTTP path and query binding",
			Method: http.MethodGet, Path: "/jobs/42?limit=10"}, status: 200},
		{Scenario: Scenario{ID: "http-post-json", Title: "HTTP JSON and validation",
			Method: http.MethodPost, Path: "/jobs"}, body: job, status: 200},
		{Scenario: Scenario{ID: "http-error", Title: "HTTP problem response", Description: "Expected HTTP 404",
			Method: http.MethodGet, Path: "/errors/42"}, status: 404},
		{Scenario: Scenario{ID: "http-echo-large", Title: "HTTP large JSON echo", Description: "Approximately 100 KiB",
			Method: http.MethodPost, Path: "/echo/large"}, body: largeBody(), status: 200},
		{Scenario: Scenario{ID: "http-list", Title: "HTTP 1,000-item list",
			Method: http.MethodGet, Path: "/list?n=1000"}, status: 200},
		{Scenario: Scenario{ID: "http-middleware", Title: "HTTP middleware and resolver", Description: "Five pre-handler context updates and one resolved value",
			Method: http.MethodGet, Path: "/mw/42"}, status: 200},
		{Scenario: Scenario{ID: "mcp-tools-call", Title: "MCP tools/call", Channel: "mcp", Method: http.MethodPost, Path: "/mcp"},
			body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"job_create","arguments":` + job + `}}`, status: 200},
	}
	for i := range cases {
		cases[i].Mode = "closed"
		cases[i].Framework = "origo"
		if cases[i].Channel == "" {
			cases[i].Channel = "http"
		}
	}
	if rate > 0 {
		for _, closed := range cases[1:3] {
			open := closed
			open.ID += "-open"
			open.Title += " (fixed rate)"
			open.Mode = "open"
			open.RateQPS = rate
			cases = append(cases, open)
		}
	}
	return cases
}

func largeBody() string {
	var body strings.Builder
	body.WriteString(`{"items":[`)
	name := strings.Repeat("x", 80)
	for i := range 1000 {
		if i > 0 {
			body.WriteByte(',')
		}
		_, _ = fmt.Fprintf(&body, `{"id":%d,"name":"%s"}`, i, name)
	}
	body.WriteString(`]}`)
	return body.String()
}

type macroRun struct {
	ohaRun
	readings []snapshot
}

func (cfg config) load(ctx context.Context, server *stressProcess, w workload, concurrency int, duration time.Duration) (ohaRun, error) {
	ctx, cancel := context.WithTimeout(ctx, duration+15*time.Second)
	defer cancel()
	args := []string{"--no-tui", "--disable-compression", "--output-format", "json", "-z", duration.String(), "-w", "-c", strconv.Itoa(concurrency),
		"-m", w.Method}
	if w.RateQPS > 0 {
		args = append(args, "-q", strconv.Itoa(w.RateQPS), "--latency-correction")
	}
	if w.body != "" {
		args = append(args, "-T", "application/json", "-d", w.body)
	}
	cmd := onCPUs(ctx, cfg.loadCPUs, "oha", append(args, "http://"+server.addr+w.Path)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil {
		return ohaRun{}, fmt.Errorf("oha: %w\n%s", err, stderr.String())
	}
	return parseOha(data, w.status)
}

func (cfg config) measureRun(ctx context.Context, server *stressProcess, w workload, concurrency int, duration time.Duration) (macroRun, error) {
	first, err := server.snapshot(ctx)
	if err != nil {
		return macroRun{}, err
	}
	done := make(chan struct{})
	samples := make(chan readings, 1)
	go func() { samples <- server.sample(ctx, first, done) }()
	load, err := cfg.load(ctx, server, w, concurrency, duration)
	close(done)
	measured := <-samples
	if err != nil {
		return macroRun{}, err
	}
	if measured.err != nil {
		return macroRun{}, fmt.Errorf("sample stress server: %w", measured.err)
	}
	return macroRun{ohaRun: load, readings: measured.values}, nil
}

func supportsWorkload(fw string, w workload) bool {
	return w.Channel != "mcp" || fw == "origo"
}

var openLoadBaseIDs = []string{"http-get-param", "http-post-json"}

func calibrateOpenLoadRate(fraction, closedMedianRPS float64) int {
	return max(1, int(math.Round(fraction*closedMedianRPS)))
}

func calibratedOpenLoadWorkloads(baseCases []workload, measured []Scenario, frameworks []string, fraction float64) []workload {
	if fraction <= 0 || len(frameworks) == 0 {
		return nil
	}
	refFW := frameworks[0]
	if slices.Contains(frameworks, "origo") {
		refFW = "origo"
	}
	closedRPS := make(map[string]float64, len(openLoadBaseIDs))
	for _, s := range measured {
		if s.Framework == refFW && s.Mode == "closed" && slices.Contains(openLoadBaseIDs, s.ID) {
			closedRPS[s.ID] = s.Throughput.RPS.Median
		}
	}
	caseByID := make(map[string]workload, len(baseCases))
	for _, w := range baseCases {
		if w.Mode == "closed" {
			caseByID[w.ID] = w
		}
	}
	var out []workload
	for _, id := range openLoadBaseIDs {
		rps, ok := closedRPS[id]
		if !ok || rps <= 0 {
			continue
		}
		base, ok := caseByID[id]
		if !ok {
			continue
		}
		open := base
		open.ID += "-open-load"
		open.Title += fmt.Sprintf(" (open load %.0f%%)", fraction*100)
		open.Mode = "open"
		open.RateQPS = calibrateOpenLoadRate(fraction, rps)
		for _, fw := range frameworks {
			if !supportsWorkload(fw, open) {
				continue
			}
			fwWorkload := open
			fwWorkload.Framework = fw
			out = append(out, fwWorkload)
		}
	}
	return out
}

func (cfg config) scenario(ctx context.Context, binary string, w workload, concurrency, runs int, warmup, duration time.Duration, step, total int) (Scenario, error) {
	if total > 0 {
		_, _ = fmt.Fprintf(os.Stderr, "[%d/%d] [%s] %s: concurrency %d, %d × %s\n", step, total, w.Framework, w.ID, concurrency, runs, duration)
	} else {
		_, _ = fmt.Fprintf(os.Stderr, "[%s] %s: concurrency %d, %d × %s\n", w.Framework, w.ID, concurrency, runs, duration)
	}
	server, err := cfg.startStress(ctx, binary)
	if err != nil {
		return Scenario{}, err
	}
	defer server.stop()
	if warmup > 0 {
		if _, err := cfg.load(ctx, server, w, concurrency, warmup); err != nil {
			return Scenario{}, fmt.Errorf("%s warmup: %w", w.ID, err)
		}
	}
	measured := make([]macroRun, 0, runs)
	for i := range runs {
		result, err := cfg.measureRun(ctx, server, w, concurrency, duration)
		if err != nil {
			return Scenario{}, fmt.Errorf("%s run %d: %w", w.ID, i+1, err)
		}
		measured = append(measured, result)
	}
	report := w.Scenario
	report.Runs, report.Concurrency = runs, concurrency
	representative := aggregateRuns(&report, measured)
	resourceStats(&report, representative)
	return report, nil
}

func aggregateRuns(report *Scenario, runs []macroRun) macroRun {
	report.Throughput.RPS = measure(runs, func(r macroRun) float64 { return r.rps })
	for _, r := range runs {
		report.Throughput.TotalRequests += r.requests
		report.Throughput.Errors += r.errors
	}
	report.Throughput.ErrorRate = float64(report.Throughput.Errors) / float64(report.Throughput.TotalRequests)
	p50 := measure(runs, func(r macroRun) float64 { return r.latency.P50 })
	p90 := measure(runs, func(r macroRun) float64 { return r.latency.P90 })
	p95 := measure(runs, func(r macroRun) float64 { return r.latency.P95 })
	p99 := measure(runs, func(r macroRun) float64 { return r.latency.P99 })
	maxLatency := measure(runs, func(r macroRun) float64 { return r.latency.Max })
	report.LatencySpreadMs = latencySpread{P50: p50, P90: p90, P95: p95, P99: p99, Max: maxLatency}
	report.LatencyMs = latency{
		Min:    measure(runs, func(r macroRun) float64 { return r.latency.Min }).Median,
		Mean:   measure(runs, func(r macroRun) float64 { return r.latency.Mean }).Median,
		Stddev: measure(runs, func(r macroRun) float64 { return r.latency.Stddev }).Median,
		P50:    p50.Median,
		P75:    measure(runs, func(r macroRun) float64 { return r.latency.P75 }).Median,
		P90:    p90.Median,
		P95:    p95.Median,
		P99:    p99.Median,
		P999:   measure(runs, func(r macroRun) float64 { return r.latency.P999 }).Median,
		Max:    maxLatency.Median,
	}
	curve := map[float64][]float64{}
	for _, run := range runs {
		for _, p := range run.percentiles {
			curve[p.P] = append(curve[p.P], p.Ms)
		}
	}
	report.Percentiles = make([]percentile, 0, len(curve))
	for p, values := range curve {
		report.Percentiles = append(report.Percentiles, percentile{P: p, Ms: stats(values).Median})
	}
	slices.SortFunc(report.Percentiles, func(a, b percentile) int { return cmp.Compare(a.P, b.P) })
	slices.SortStableFunc(runs, func(a, b macroRun) int { return cmp.Compare(a.rps, b.rps) })
	representative := runs[len(runs)/2]
	report.Histogram = representative.histogram
	return representative
}

func (cfg config) macro(ctx context.Context, report *BenchReport, binaries map[string]string) error {
	cases := workloads(cfg.rate)
	var mainWorkloads []workload
	for _, w := range cases {
		if !cfg.filter.MatchString(w.ID) {
			continue
		}
		for _, fw := range cfg.frameworks {
			if !supportsWorkload(fw, w) {
				continue
			}
			fwWorkload := w
			fwWorkload.Framework = fw
			mainWorkloads = append(mainWorkloads, fwWorkload)
		}
	}
	if len(mainWorkloads) == 0 {
		return fmt.Errorf("no scenarios match %s", cfg.filter)
	}

	caseByID := make(map[string]workload, len(cases))
	for _, w := range cases {
		if w.Mode == "closed" {
			caseByID[w.ID] = w
		}
	}
	var scalingCases []workload
	if len(cfg.scaling) > 0 {
		for _, id := range cfg.scalingScenarios {
			if w, ok := caseByID[id]; ok && cfg.filter.MatchString(w.ID) {
				scalingCases = append(scalingCases, w)
			}
		}
	}
	type scalingJob struct {
		w           workload
		concurrency int
	}
	var scalingWorkloads []scalingJob
	for _, w := range scalingCases {
		for _, concurrency := range cfg.scaling {
			for _, fw := range cfg.frameworks {
				if !supportsWorkload(fw, w) {
					continue
				}
				fwWorkload := w
				fwWorkload.Framework = fw
				scalingWorkloads = append(scalingWorkloads, scalingJob{w: fwWorkload, concurrency: concurrency})
			}
		}
	}

	mainJobs := len(mainWorkloads)
	openLoadJobs := 0
	if cfg.openLoadFraction > 0 {
		for _, id := range openLoadBaseIDs {
			if cfg.filter.MatchString(id) {
				openLoadJobs += len(cfg.frameworks)
			}
		}
	}
	scalingJobs := len(scalingWorkloads)
	soakJobs := 0
	if cfg.soak > 0 {
		soakJobs = 1
	}
	totalJobs := mainJobs + openLoadJobs + scalingJobs + soakJobs

	est := time.Duration(mainJobs+openLoadJobs)*(cfg.warmup+time.Duration(cfg.runs)*cfg.duration) +
		time.Duration(scalingJobs)*(cfg.scalingWarmup+time.Duration(cfg.scalingRuns)*cfg.scalingDuration)
	if cfg.soak > 0 {
		est += cfg.warmup + cfg.soak
	}
	_, _ = fmt.Fprintf(os.Stderr, "==> Macro plan: %d scenario runs (%s warmup + %d × %s), %d scaling runs (%s warmup + %d × %s), estimated ~%s\n",
		mainJobs+openLoadJobs, cfg.warmup, cfg.runs, cfg.duration,
		scalingJobs, cfg.scalingWarmup, cfg.scalingRuns, cfg.scalingDuration,
		est.Round(time.Second))

	step := 0
	for _, fwWorkload := range mainWorkloads {
		step++
		result, err := cfg.scenario(ctx, binaries[fwWorkload.Framework], fwWorkload, cfg.concurrency, cfg.runs, cfg.warmup, cfg.duration, step, totalJobs)
		if err != nil {
			return err
		}
		report.Scenarios = append(report.Scenarios, result)
	}
	for _, fwWorkload := range calibratedOpenLoadWorkloads(cases, report.Scenarios, cfg.frameworks, cfg.openLoadFraction) {
		step++
		result, err := cfg.scenario(ctx, binaries[fwWorkload.Framework], fwWorkload, cfg.concurrency, cfg.runs, cfg.warmup, cfg.duration, step, totalJobs)
		if err != nil {
			return err
		}
		report.Scenarios = append(report.Scenarios, result)
	}
	for _, job := range scalingWorkloads {
		step++
		result, err := cfg.scenario(ctx, binaries[job.w.Framework], job.w, job.concurrency, cfg.scalingRuns, cfg.scalingWarmup, cfg.scalingDuration, step, totalJobs)
		if err != nil {
			return err
		}
		report.Scaling = append(report.Scaling, ScalingPoint{
			Scenario: job.w.ID, Framework: job.w.Framework, Concurrency: job.concurrency,
			RPS: result.Throughput.RPS.Median, P50Ms: result.LatencyMs.P50, P99Ms: result.LatencyMs.P99,
			CPUCores: result.CPU.CoresAvg, UsPerReq: result.CPU.UsPerReq,
		})
	}
	if cfg.soak > 0 {
		step++
		soakFW := cfg.frameworks[0]
		if slices.Contains(cfg.frameworks, "origo") {
			soakFW = "origo"
		}
		soakWorkload := cases[2]
		soakWorkload.Framework = soakFW
		result, err := cfg.scenario(ctx, binaries[soakFW], soakWorkload, cfg.concurrency, 1, cfg.warmup, cfg.soak, step, totalJobs)
		if err != nil {
			return err
		}
		report.Soak = &Soak{Scenario: result.ID, Duration: cfg.soak.String(), Timeline: result.Timeline}
	}
	return nil
}

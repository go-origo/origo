// Command runner measures origo and writes the benchmark report used by the docs.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const resultsDir = "bench/results"

var allFrameworks = []string{"origo", "net/http", "chi", "gin", "echo", "huma", "rivaas"}

var frameworkSlugs = map[string]string{
	"origo":    "origo",
	"net/http": "nethttp",
	"chi":      "chi",
	"gin":      "gin",
	"echo":     "echo",
	"huma":     "huma",
	"rivaas":   "rivaas",
}

type config struct {
	warmup, duration, scalingWarmup, scalingDuration, microTime, soak time.Duration
	runs, concurrency, rate, scalingRuns                              int
	openLoadFraction                                                  float64
	microCount, startupRuns, gomaxprocs                               int
	serverCPUs, loadCPUs, out                                         string
	skipMicro, skipMacro                                              bool
	filter                                                            *regexp.Regexp
	scaling                                                           []int
	scalingScenarios                                                  []string
	frameworks                                                        []string
}

func validateOpenLoadFraction(f float64) error {
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f >= 1 {
		return fmt.Errorf("open-load-fraction must be 0 or between 0 and 1, got %v", f)
	}
	return nil
}

func parseFrameworks(spec string) ([]string, error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return nil, fmt.Errorf("frameworks must not be empty")
	}
	var out []string
	for part := range strings.SplitSeq(trimmed, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			return nil, fmt.Errorf("empty framework name in %q", spec)
		}
		if name == "all" {
			for _, fw := range allFrameworks {
				if !slices.Contains(out, fw) {
					out = append(out, fw)
				}
			}
			continue
		}
		if _, ok := frameworkSlugs[name]; !ok {
			return nil, fmt.Errorf("unknown framework %q (valid: all, %s)", name, strings.Join(allFrameworks, ", "))
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out, nil
}

func parseScalingScenarios(spec string) ([]string, error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return nil, fmt.Errorf("scaling scenarios must not be empty")
	}
	closedCases := workloads(0)
	valid := make(map[string]bool, len(closedCases))
	validList := make([]string, 0, len(closedCases))
	for _, w := range closedCases {
		if !valid[w.ID] {
			valid[w.ID] = true
			validList = append(validList, w.ID)
		}
	}
	var out []string
	for part := range strings.SplitSeq(trimmed, ",") {
		id := strings.TrimSpace(part)
		if id == "" {
			return nil, fmt.Errorf("empty scaling scenario in %q", spec)
		}
		if !valid[id] {
			return nil, fmt.Errorf("unknown scaling scenario %q (valid: %s)", id, strings.Join(validList, ", "))
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

func parseConfig() (config, error) {
	var cfg config
	flag.DurationVar(&cfg.warmup, "warmup", 2*time.Second, "discarded warmup before each scenario")
	flag.DurationVar(&cfg.duration, "duration", 3*time.Second, "duration of each measured load run")
	flag.IntVar(&cfg.runs, "runs", 3, "measured runs per scenario")
	flag.IntVar(&cfg.concurrency, "concurrency", 64, "concurrent connections")
	flag.IntVar(&cfg.rate, "rate", 5000, "fixed QPS for open-loop scenarios (0 disables them)")
	flag.Float64Var(&cfg.openLoadFraction, "open-load-fraction", 0, "optional fraction (0 < f < 1) of closed-loop median RPS for calibrated open-load runs (0 disables)")
	scaling := flag.String("scaling", "1,8,32,128,512", "scaling concurrency list (empty disables scaling)")
	flag.DurationVar(&cfg.scalingWarmup, "scaling-warmup", time.Second, "discarded warmup before each scaling point")
	flag.DurationVar(&cfg.scalingDuration, "scaling-duration", 2*time.Second, "duration of each measured scaling run")
	flag.IntVar(&cfg.scalingRuns, "scaling-runs", 3, "measured runs per scaling point")
	scalingScenarios := flag.String("scaling-scenarios", "http-get-param", "comma-separated closed-loop scenario IDs for scaling sweep")
	flag.DurationVar(&cfg.soak, "soak", 0, "optional HTTP POST soak duration")
	flag.IntVar(&cfg.microCount, "micro-count", 3, "repeats per Go microbenchmark")
	flag.DurationVar(&cfg.microTime, "micro-time", 500*time.Millisecond, "benchtime per Go microbenchmark")
	flag.IntVar(&cfg.startupRuns, "startup-runs", 5, "cold process launches")
	flag.StringVar(&cfg.serverCPUs, "server-cpus", "", "taskset CPU list for the server")
	flag.StringVar(&cfg.loadCPUs, "load-cpus", "", "taskset CPU list for oha")
	flag.IntVar(&cfg.gomaxprocs, "gomaxprocs", 0, "server GOMAXPROCS (0 keeps the Go default or inherited environment)")
	filter := flag.String("scenario", ".", "regular expression matching scenario IDs")
	frameworksFlag := flag.String("frameworks", "origo", "comma-separated frameworks or \"all\" (origo, net/http, chi, gin, echo, huma, rivaas)")
	flag.BoolVar(&cfg.skipMicro, "skip-micro", false, "omit Go microbenchmarks")
	flag.BoolVar(&cfg.skipMacro, "skip-macro", false, "omit load, scaling, and soak runs")
	flag.StringVar(&cfg.out, "out", "", "report path (default writes a dated report and latest.json)")
	flag.Parse()

	if flag.NArg() != 0 {
		return cfg, fmt.Errorf("unexpected positional argument %q", flag.Arg(0))
	}
	if cfg.warmup < 0 || cfg.scalingWarmup < 0 || cfg.duration <= 0 || cfg.soak < 0 || cfg.runs <= 0 || cfg.concurrency <= 0 ||
		cfg.rate < 0 || cfg.scalingDuration <= 0 || cfg.scalingRuns <= 0 || cfg.microCount <= 0 ||
		cfg.microTime <= 0 || cfg.startupRuns <= 0 || cfg.gomaxprocs < 0 {
		return cfg, fmt.Errorf("durations and counts must be positive unless the flag supports zero")
	}
	if err := validateOpenLoadFraction(cfg.openLoadFraction); err != nil {
		return cfg, err
	}
	if cfg.skipMacro && cfg.soak > 0 {
		return cfg, fmt.Errorf("-soak requires macrobenchmarks")
	}
	cfg.scaling = []int{}
	if *scaling != "" {
		for value := range strings.SplitSeq(*scaling, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || n <= 0 || slices.Contains(cfg.scaling, n) {
				return cfg, fmt.Errorf("scaling requires unique positive concurrencies, got %q", value)
			}
			cfg.scaling = append(cfg.scaling, n)
		}
	}
	var err error
	if len(cfg.scaling) > 0 {
		cfg.scalingScenarios, err = parseScalingScenarios(*scalingScenarios)
		if err != nil {
			return cfg, err
		}
	}
	cfg.filter, err = regexp.Compile(*filter)
	if err != nil {
		return cfg, fmt.Errorf("scenario filter: %w", err)
	}
	cfg.frameworks, err = parseFrameworks(*frameworksFlag)
	if err != nil {
		return cfg, err
	}
	if cfg.serverCPUs != "" || cfg.loadCPUs != "" {
		if _, err := exec.LookPath("taskset"); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "warning: taskset unavailable, running without requested CPU affinity")
			cfg.serverCPUs, cfg.loadCPUs = "", ""
		}
	}
	return cfg, nil
}

func parseMemTotal(contents string) uint64 {
	raw := procField(contents, "MemTotal")
	if raw == "" {
		return 0
	}
	var kb uint64
	if n, err := fmt.Sscanf(raw, "%d kB", &kb); err != nil || n != 1 {
		return 0
	}
	return kb * 1024
}

func metadata(ctx context.Context, cfg config, now time.Time) (Meta, error) {
	commit, err := exec.CommandContext(ctx, "git", "rev-parse", "HEAD").Output()
	if err != nil {
		return Meta{}, fmt.Errorf("git revision: %w", err)
	}
	status, err := exec.CommandContext(ctx, "git", "status", "--porcelain").Output()
	if err != nil {
		return Meta{}, fmt.Errorf("git status: %w", err)
	}
	oha, err := exec.CommandContext(ctx, "oha", "--version").Output()
	if err != nil {
		if !cfg.skipMacro {
			return Meta{}, fmt.Errorf("oha version: %w", err)
		}
		oha = []byte("unavailable")
	}
	host, err := readHostInfo(ctx)
	if err != nil {
		return Meta{}, err
	}
	return Meta{
		GeneratedAt: now.Format(time.RFC3339), Commit: strings.TrimSpace(string(commit)), Dirty: len(status) > 0,
		GoVersion: runtime.Version(), OS: runtime.GOOS, Arch: runtime.GOARCH, Kernel: host.kernel,
		CPUModel: host.cpuModel, CPUs: runtime.NumCPU(), MemoryBytes: host.memoryBytes,
		Governor: host.governor, ServerCPUs: cfg.serverCPUs, LoadCPUs: cfg.loadCPUs,
		OhaVersion: strings.TrimSpace(string(oha)),
		Notes: fmt.Sprintf("%s. Latency stddev is estimated from oha histogram buckets. "+
			"Scaling (%s): %s warmup, %d runs at %s. Micro: count=%d, benchtime=%s. Startup: %d runs. Scenario filter: %s. Frameworks: %s.",
			cpuTimeSource, strings.Join(cfg.scalingScenarios, ","), cfg.scalingWarmup, cfg.scalingRuns, cfg.scalingDuration,
			cfg.microCount, cfg.microTime, cfg.startupRuns, cfg.filter, strings.Join(cfg.frameworks, ",")),
		Config: reportConfig{
			Warmup: cfg.warmup.String(), Duration: cfg.duration.String(), Runs: cfg.runs,
			Concurrency: cfg.concurrency, ScalingConcurrency: cfg.scaling, RateQPS: cfg.rate,
		},
	}, nil
}

func buildFramework(ctx context.Context, tmpDir, fw string) (string, error) {
	slug := frameworkSlugs[fw]
	binary := filepath.Join(tmpDir, slug)
	var cmd *exec.Cmd
	if fw == "origo" {
		cmd = exec.CommandContext(ctx, "go", "build", "-ldflags=-s -w", "-o", binary, "./bench/stress") //nolint:gosec // G204: builds local benchmark binary into temp dir
	} else {
		cmd = exec.CommandContext(ctx, "go", "-C", "bench/competitors", "build", "-ldflags=-s -w", "-o", binary, "./cmd/"+slug) //nolint:gosec // G204: slug comes from fixed frameworkSlugs map
	}
	if output, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build %s: %w\n%s", fw, err, output)
	}
	return binary, nil
}

func (cfg config) measureStartup(ctx context.Context, fw, binary string) (FrameworkStartup, int, error) {
	file, err := os.Stat(binary)
	if err != nil {
		return FrameworkStartup{}, 0, err
	}
	timings := make([]float64, 0, cfg.startupRuns)
	idle := make([]snapshot, 0, cfg.startupRuns)
	for range cfg.startupRuns {
		server, err := cfg.startStress(ctx, binary)
		if err != nil {
			return FrameworkStartup{}, 0, err
		}
		reading, err := server.snapshot(ctx)
		server.stop()
		if err != nil {
			return FrameworkStartup{}, 0, err
		}
		timings = append(timings, float64(server.coldStart)/float64(time.Millisecond))
		idle = append(idle, reading)
	}
	return FrameworkStartup{
		Framework:     fw,
		ColdStartMs:   stats(timings),
		BinaryBytes:   file.Size(),
		IdleRSSBytes:  measure(idle, func(s snapshot) float64 { return float64(s.rssBytes) }).Median,
		IdleHeapBytes: measure(idle, func(s snapshot) float64 { return float64(s.goMetrics.HeapBytes) }).Median,
	}, idle[0].goMetrics.GOMAXPROCS, nil
}

func writeReport(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".bench-report-*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(os.Stderr, "Wrote", path)
	return nil
}

func run(ctx context.Context) error {
	if len(os.Args) > 1 && os.Args[1] == "check-benchstat" {
		if len(os.Args) != 3 {
			return fmt.Errorf("usage: runner check-benchstat <benchstat.csv>")
		}
		return checkBenchstatFile(os.Args[2])
	}
	cfg, err := parseConfig()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	meta, err := metadata(ctx, cfg, now)
	if err != nil {
		return err
	}
	report := BenchReport{
		SchemaVersion: 1, Meta: meta,
		Micro: []MicroBench{}, Scenarios: []Scenario{}, Scaling: []ScalingPoint{},
		Startup: Startup{Build: []buildPoint{}},
	}

	tmp, err := os.MkdirTemp("", "origo-bench-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	type buildResult struct {
		path string
		err  error
	}
	built := make([]buildResult, len(cfg.frameworks))
	var wg sync.WaitGroup
	for i, fw := range cfg.frameworks {
		wg.Go(func() {
			path, err := buildFramework(ctx, tmp, fw)
			built[i] = buildResult{path: path, err: err}
		})
	}
	wg.Wait()
	binaries := make(map[string]string, len(cfg.frameworks))
	for i, fw := range cfg.frameworks {
		if built[i].err != nil {
			return built[i].err
		}
		binaries[fw] = built[i].path
	}

	primaryFW := cfg.frameworks[0]
	if slices.Contains(cfg.frameworks, "origo") {
		primaryFW = "origo"
	}
	var startups []FrameworkStartup
	if len(cfg.frameworks) > 1 {
		startups = make([]FrameworkStartup, 0, len(cfg.frameworks))
	}
	for _, fw := range cfg.frameworks {
		st, procs, err := cfg.measureStartup(ctx, fw, binaries[fw])
		if err != nil {
			return fmt.Errorf("startup (%s): %w", fw, err)
		}
		if fw == primaryFW {
			report.Meta.GOMAXPROCS = procs
			report.Startup.ColdStartMs = st.ColdStartMs
			report.Startup.BinaryBytes = st.BinaryBytes
			report.Startup.IdleRSSBytes = st.IdleRSSBytes
			report.Startup.IdleHeapBytes = st.IdleHeapBytes
		}
		if len(cfg.frameworks) > 1 {
			startups = append(startups, st)
		}
	}
	report.FrameworkStartups = startups

	if !cfg.skipMacro {
		if err := cfg.macro(ctx, &report, binaries); err != nil {
			return err
		}
	}
	if !cfg.skipMicro {
		report.Micro, err = runMicro(ctx, cfg.microCount, cfg.microTime)
		if err != nil {
			return err
		}
		report.Startup.Build = buildPoints(report.Micro)
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if cfg.out != "" {
		return writeReport(cfg.out, data)
	}
	path := filepath.Join(resultsDir, now.Format("2006-01-02")+"-"+report.Meta.Commit[:12]+".json")
	if err := writeReport(path, data); err != nil {
		return err
	}
	return writeReport(filepath.Join(resultsDir, "latest.json"), data)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx)
	stop()
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "bench runner:", err)
		os.Exit(1)
	}
}

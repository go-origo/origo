package main

// BenchReport mirrors schema version 1 in website/src/components/bench/types.ts.
type BenchReport struct {
	SchemaVersion     int                `json:"schemaVersion"`
	Meta              Meta               `json:"meta"`
	Micro             []MicroBench       `json:"micro"`
	Scenarios         []Scenario         `json:"scenarios"`
	Scaling           []ScalingPoint     `json:"scaling"`
	Startup           Startup            `json:"startup"`
	FrameworkStartups []FrameworkStartup `json:"frameworkStartups,omitempty"`
	Soak              *Soak              `json:"soak,omitempty"`
}

// Stat describes the distribution of values across repeated runs.
type Stat struct {
	Min    float64 `json:"min"`
	Mean   float64 `json:"mean"`
	Median float64 `json:"median"`
	Max    float64 `json:"max"`
	Stddev float64 `json:"stddev"`
}

// MinMeanMax describes the spread of measured memory usage.
type MinMeanMax struct {
	Min  float64 `json:"min"`
	Mean float64 `json:"mean"`
	Max  float64 `json:"max"`
}

// Meta identifies the revision, machine, and load configuration.
type Meta struct {
	GeneratedAt string       `json:"generatedAt"`
	Commit      string       `json:"commit"`
	Dirty       bool         `json:"dirty"`
	GoVersion   string       `json:"goVersion"`
	OS          string       `json:"os"`
	Arch        string       `json:"arch"`
	Kernel      string       `json:"kernel"`
	CPUModel    string       `json:"cpuModel"`
	CPUs        int          `json:"cpus"`
	GOMAXPROCS  int          `json:"gomaxprocs"`
	MemoryBytes uint64       `json:"memoryBytes,omitempty"`
	Governor    string       `json:"governor,omitempty"`
	ServerCPUs  string       `json:"serverCPUs,omitempty"`
	LoadCPUs    string       `json:"loadCPUs,omitempty"`
	OhaVersion  string       `json:"ohaVersion"`
	Host        string       `json:"host,omitempty"`
	Notes       string       `json:"notes,omitempty"`
	Config      reportConfig `json:"config"`
}

type reportConfig struct {
	Warmup             string `json:"warmup"`
	Duration           string `json:"duration"`
	Runs               int    `json:"runs"`
	Concurrency        int    `json:"concurrency"`
	ScalingConcurrency []int  `json:"scalingConcurrency"`
	RateQPS            int    `json:"rateQPS,omitempty"`
}

// MicroBench aggregates repeated Go benchmark results.
type MicroBench struct {
	Pkg         string  `json:"pkg"`
	Name        string  `json:"name"`
	Samples     int     `json:"samples"`
	NsPerOp     Stat    `json:"nsPerOp"`
	BytesPerOp  float64 `json:"bytesPerOp"`
	AllocsPerOp float64 `json:"allocsPerOp"`
}

// Scenario reports a measured workload and its server resource usage.
type Scenario struct {
	ID              string        `json:"id"`
	Title           string        `json:"title"`
	Description     string        `json:"description,omitempty"`
	Channel         string        `json:"channel"`
	Framework       string        `json:"framework"`
	Method          string        `json:"method"`
	Path            string        `json:"path"`
	Mode            string        `json:"mode"`
	Concurrency     int           `json:"concurrency"`
	RateQPS         int           `json:"rateQPS,omitempty"`
	Runs            int           `json:"runs"`
	Throughput      throughput    `json:"throughput"`
	LatencyMs       latency       `json:"latencyMs"`
	LatencySpreadMs latencySpread `json:"latencySpreadMs"`
	Percentiles     []percentile  `json:"percentiles"`
	Histogram       []bucket      `json:"histogram"`
	CPU             cpuUsage      `json:"cpu"`
	Memory          memoryUsage   `json:"memory"`
	GC              gcUsage       `json:"gc"`
	Goroutines      minMax        `json:"goroutines"`
	FDs             minMax        `json:"fds"`
	Timeline        []Sample      `json:"timeline"`
}

type throughput struct {
	RPS           Stat    `json:"rps"`
	TotalRequests uint64  `json:"totalRequests"`
	Errors        uint64  `json:"errors"`
	ErrorRate     float64 `json:"errorRate"`
}

type latency struct {
	Min    float64 `json:"min"`
	Mean   float64 `json:"mean"`
	Stddev float64 `json:"stddev"`
	P50    float64 `json:"p50"`
	P75    float64 `json:"p75"`
	P90    float64 `json:"p90"`
	P95    float64 `json:"p95"`
	P99    float64 `json:"p99"`
	P999   float64 `json:"p999"`
	Max    float64 `json:"max"`
}

type latencySpread struct {
	P50 Stat `json:"p50"`
	P90 Stat `json:"p90"`
	P95 Stat `json:"p95"`
	P99 Stat `json:"p99"`
	Max Stat `json:"max"`
}

type percentile struct {
	P  float64 `json:"p"`
	Ms float64 `json:"ms"`
}

type bucket struct {
	LeMs  float64 `json:"leMs"`
	Count uint64  `json:"count"`
}

type cpuUsage struct {
	CoresAvg float64 `json:"coresAvg"`
	CoresMax float64 `json:"coresMax"`
	UserSec  float64 `json:"userSec"`
	SysSec   float64 `json:"sysSec"`
	UsPerReq float64 `json:"usPerReq"`
}

type memoryUsage struct {
	RSSBytes       MinMeanMax `json:"rssBytes"`
	HeapInuseBytes MinMeanMax `json:"heapInuseBytes"`
	BytesPerReq    float64    `json:"bytesPerReq"`
	AllocsPerReq   float64    `json:"allocsPerReq"`
}

type gcUsage struct {
	Cycles      uint64  `json:"cycles"`
	PauseP50Us  float64 `json:"pauseP50Us"`
	PauseP99Us  float64 `json:"pauseP99Us"`
	PauseMaxUs  float64 `json:"pauseMaxUs"`
	CPUFraction float64 `json:"cpuFraction"`
}

type minMax struct {
	Min uint64 `json:"min"`
	Max uint64 `json:"max"`
}

// Sample records server usage since the previous sample.
type Sample struct {
	TMs        float64   `json:"tMs"`
	CPUCores   float64   `json:"cpuCores"`
	RSSBytes   uint64    `json:"rssBytes"`
	HeapBytes  uint64    `json:"heapBytes"`
	Goroutines uint64    `json:"goroutines"`
	RPS        *float64  `json:"rps,omitempty"`
	GCPauseUs  []float64 `json:"gcPauseUs,omitempty"`
}

// ScalingPoint summarizes throughput and latency at one concurrency.
type ScalingPoint struct {
	Scenario    string  `json:"scenario"`
	Framework   string  `json:"framework"`
	Concurrency int     `json:"concurrency"`
	RPS         float64 `json:"rps"`
	P50Ms       float64 `json:"p50Ms"`
	P99Ms       float64 `json:"p99Ms"`
	CPUCores    float64 `json:"cpuCores"`
	UsPerReq    float64 `json:"usPerReq"`
}

// Startup measures process readiness, idle memory, and application build cost.
type Startup struct {
	ColdStartMs   Stat         `json:"coldStartMs"`
	BinaryBytes   int64        `json:"binaryBytes"`
	IdleRSSBytes  float64      `json:"idleRSSBytes"`
	IdleHeapBytes float64      `json:"idleHeapBytes"`
	Build         []buildPoint `json:"build"`
}

// FrameworkStartup summarizes process startup and binary footprint for one framework.
type FrameworkStartup struct {
	Framework     string  `json:"framework"`
	ColdStartMs   Stat    `json:"coldStartMs"`
	BinaryBytes   int64   `json:"binaryBytes"`
	IdleRSSBytes  float64 `json:"idleRSSBytes"`
	IdleHeapBytes float64 `json:"idleHeapBytes"`
}

type buildPoint struct {
	Commands    int     `json:"commands"`
	NsPerOp     float64 `json:"nsPerOp"`
	BytesPerOp  float64 `json:"bytesPerOp"`
	AllocsPerOp float64 `json:"allocsPerOp"`
}

// Soak contains resource samples from an extended run.
type Soak struct {
	Scenario string   `json:"scenario"`
	Duration string   `json:"duration"`
	Timeline []Sample `json:"timeline"`
}

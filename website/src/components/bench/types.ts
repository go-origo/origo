// Contract between bench/runner (Go, writes JSON) and the docs charts (reads JSON).
// bench/runner/report.go mirrors these types; change both together and bump schemaVersion.

/** Spread of one value across repeated runs. */
export interface Stat {
  min: number;
  mean: number;
  median: number;
  max: number;
  stddev: number;
}

export interface MinMeanMax {
  min: number;
  mean: number;
  max: number;
}

export interface BenchReport {
  schemaVersion: 1;
  meta: Meta;
  micro: MicroBench[];
  scenarios: Scenario[];
  scaling: ScalingPoint[];
  startup: Startup;
  frameworkStartups?: FrameworkStartup[];
  soak?: Soak;
}

export interface Meta {
  generatedAt: string; // RFC 3339
  commit: string;
  dirty: boolean;
  goVersion: string;
  os: string;
  arch: string;
  kernel: string;
  cpuModel: string;
  cpus: number;
  gomaxprocs: number;
  memoryBytes?: number;
  governor?: string; // e.g. "performance"
  serverCPUs?: string; // taskset list, e.g. "0-3"
  loadCPUs?: string;
  ohaVersion: string;
  host?: string;
  notes?: string;
  config: {
    warmup: string; // Go duration
    duration: string;
    runs: number;
    concurrency: number; // default for scenarios
    scalingConcurrency: number[];
    rateQPS?: number; // open-loop target rate
  };
}

/** One `go test -bench` result aggregated over -count runs. */
export interface MicroBench {
  pkg: string; // e.g. "github.com/origo-go/origo/core"
  name: string; // without "Benchmark" prefix and -GOMAXPROCS suffix
  samples: number;
  nsPerOp: Stat;
  bytesPerOp: number;
  allocsPerOp: number;
}

export type Channel = 'http' | 'mcp' | 'ws' | 'grpc';

export interface Scenario {
  id: string; // stable slug, e.g. "http-get-param"
  title: string;
  description?: string;
  channel: Channel;
  framework: string; // "origo", "net/http", later competitors
  method: string;
  path: string;
  mode: 'closed' | 'open'; // closed = max throughput, open = fixed rate + latency correction
  concurrency: number;
  rateQPS?: number;
  runs: number;

  throughput: {
    rps: Stat;
    totalRequests: number; // summed over measured runs
    errors: number;
    errorRate: number; // 0..1
  };

  /** Median across runs of each statistic, milliseconds. */
  latencyMs: {
    min: number;
    mean: number;
    stddev: number;
    p50: number;
    p75: number;
    p90: number;
    p95: number;
    p99: number;
    p999: number;
    max: number;
  };
  /** Run-to-run spread for the headline percentiles. */
  latencySpreadMs: { p50: Stat; p90: Stat; p95: Stat; p99: Stat; max: Stat };
  /** Percentile curve for the HDR chart: p in [0,100), e.g. 50, 90, 99, 99.9, 99.99. */
  percentiles: { p: number; ms: number }[];
  /** Latency histogram buckets (upper bound inclusive). */
  histogram: { leMs: number; count: number }[];

  cpu: {
    coresAvg: number; // CPU seconds / wall seconds
    coresMax: number;
    userSec: number;
    sysSec: number;
    usPerReq: number; // CPU microseconds per request
  };
  memory: {
    rssBytes: MinMeanMax;
    heapInuseBytes: MinMeanMax;
    bytesPerReq: number; // server-side heap bytes allocated / requests
    allocsPerReq: number; // server-side heap objects allocated / requests
  };
  gc: {
    cycles: number;
    pauseP50Us: number;
    pauseP99Us: number;
    pauseMaxUs: number;
    cpuFraction: number; // 0..1, GC CPU / total CPU
  };
  goroutines: { min: number; max: number };
  fds: { min: number; max: number };

  /** Samples from the median run, ~100ms apart. */
  timeline: Sample[];
}

export interface Sample {
  tMs: number;
  cpuCores: number;
  rssBytes: number;
  heapBytes: number;
  goroutines: number;
  rps?: number;
  gcPauseUs?: number[]; // pauses that ended in this sample window
}

export interface ScalingPoint {
  scenario: string; // Scenario.id
  framework: string;
  concurrency: number;
  rps: number;
  p50Ms: number;
  p99Ms: number;
  cpuCores: number;
  usPerReq: number;
}

export interface Startup {
  coldStartMs: Stat; // exec → OnReady printed address
  binaryBytes: number;
  idleRSSBytes: number; // after Build, before traffic
  idleHeapBytes: number;
  build: { commands: number; nsPerOp: number; bytesPerOp: number; allocsPerOp: number }[];
}

export interface FrameworkStartup {
  framework: string;
  coldStartMs: Stat;
  binaryBytes: number;
  idleRSSBytes: number;
  idleHeapBytes: number;
}

export interface Soak {
  scenario: string;
  duration: string;
  timeline: Sample[];
}

export interface PublicMeta {
  generatedAt: string;
  commit: string;
  dirty: boolean;
  goVersion: string;
  os: string;
  arch: string;
  kernel: string;
  cpuModel: string;
  cpus: number;
  gomaxprocs: number;
  memoryBytes?: number;
  governor?: string;
  serverCPUs?: string;
  loadCPUs?: string;
  ohaVersion: string;
  notes?: string;
  config: Meta['config'];
}

export interface PublicScenario {
  id: string;
  title: string;
  description?: string;
  channel: Channel;
  framework: string;
  method: string;
  path: string;
  mode: 'closed' | 'open';
  concurrency: number;
  rateQPS?: number;
  runs: number;
  throughput: Scenario['throughput'];
  latencyMs: Scenario['latencyMs'];
  cpu: {
    usPerReq: number;
    coresAvg: number;
  };
  memory: {
    bytesPerReq: number;
    allocsPerReq: number;
    rssMaxBytes: number;
  };
  gc: {
    cycles: number;
    pauseP99Us: number;
  };
}

export interface PublicBenchReport {
  schemaVersion: 1;
  meta: PublicMeta;
  scenarios: PublicScenario[];
  scaling: ScalingPoint[];
  startup: Startup;
  frameworkStartups?: FrameworkStartup[];
}

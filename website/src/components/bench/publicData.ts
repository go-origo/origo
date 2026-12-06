import type {
  BenchReport,
  PublicBenchReport,
  PublicScenario,
} from './types';

export type WorkloadCategory = 'core' | 'payload' | 'protocol';

export interface WorkloadMeta {
  label: string;
  shortLabel: string;
  tagline: string;
  category: WorkloadCategory;
}

const WORKLOAD_META: Record<string, WorkloadMeta> = {
  'http-ping': {
    label: 'Ping / Health Check',
    shortLabel: 'Ping',
    tagline: 'Minimal route returning static JSON',
    category: 'core',
  },
  'http-get-param': {
    label: 'Path & Query Binding',
    shortLabel: 'Path & Query',
    tagline: 'Typed path ID and query parameter binding',
    category: 'core',
  },
  'http-get-param-open': {
    label: 'Path & Query Binding',
    shortLabel: 'Path & Query',
    tagline: 'Typed path ID and query parameter binding',
    category: 'core',
  },
  'http-post-json': {
    label: 'JSON + Validation',
    shortLabel: 'JSON + Validate',
    tagline: 'JSON decode, duration parsing, and field validation',
    category: 'core',
  },
  'http-post-json-open': {
    label: 'JSON + Validation',
    shortLabel: 'JSON + Validate',
    tagline: 'JSON decode, duration parsing, and field validation',
    category: 'core',
  },
  'http-error': {
    label: 'Typed Error (RFC 9457)',
    shortLabel: 'Error (404)',
    tagline: 'Structured application/problem+json failure response',
    category: 'core',
  },
  'http-middleware': {
    label: '5× Middleware + Resolver',
    shortLabel: 'Middleware ×5',
    tagline: 'Full pipeline with five middleware layers and resolver',
    category: 'core',
  },
  'mcp-tools-call': {
    label: 'MCP Tool Call',
    shortLabel: 'MCP Tool',
    tagline: 'Same Go command invoked over Streamable HTTP MCP',
    category: 'protocol',
  },
  'http-list': {
    label: '1,000-Item JSON List',
    shortLabel: '1k JSON List',
    tagline: 'Serializing a 1,000-element typed JSON response',
    category: 'payload',
  },
  'http-echo-large': {
    label: '100 KB JSON Echo',
    shortLabel: '100 KB Echo',
    tagline: 'Decoding and re-encoding a ~100 KB JSON payload',
    category: 'payload',
  },
};

export function workloadMeta(
  s: Pick<PublicScenario, 'id' | 'title' | 'description'>,
): WorkloadMeta {
  return (
    WORKLOAD_META[s.id] ?? {
      label: s.title,
      shortLabel: s.title,
      tagline: s.description ?? '',
      category: 'core',
    }
  );
}

/** Strips timelines, histograms, microbenchmarks, and soak samples for the public docs island. */
export function toPublicBenchReport(report: BenchReport): PublicBenchReport {
  return {
    schemaVersion: report.schemaVersion,
    meta: {
      generatedAt: report.meta.generatedAt,
      commit: report.meta.commit,
      dirty: report.meta.dirty,
      goVersion: report.meta.goVersion,
      os: report.meta.os,
      arch: report.meta.arch,
      kernel: report.meta.kernel,
      cpuModel: report.meta.cpuModel,
      cpus: report.meta.cpus,
      gomaxprocs: report.meta.gomaxprocs,
      ...(report.meta.memoryBytes ? { memoryBytes: report.meta.memoryBytes } : {}),
      governor: report.meta.governor,
      ...(report.meta.serverCPUs ? { serverCPUs: report.meta.serverCPUs } : {}),
      ...(report.meta.loadCPUs ? { loadCPUs: report.meta.loadCPUs } : {}),
      ohaVersion: report.meta.ohaVersion,
      notes: report.meta.notes,
      config: report.meta.config,
    },
    scenarios: report.scenarios.map((s) => ({
      id: s.id,
      title: s.title,
      description: s.description,
      channel: s.channel,
      framework: s.framework,
      method: s.method,
      path: s.path,
      mode: s.mode,
      concurrency: s.concurrency,
      rateQPS: s.rateQPS,
      runs: s.runs,
      throughput: s.throughput,
      latencyMs: s.latencyMs,
      cpu: {
        usPerReq: s.cpu.usPerReq,
        coresAvg: s.cpu.coresAvg,
      },
      memory: {
        bytesPerReq: s.memory.bytesPerReq,
        allocsPerReq: s.memory.allocsPerReq,
        rssMaxBytes: s.memory.rssBytes.max,
      },
      gc: {
        cycles: s.gc.cycles,
        pauseP99Us: s.gc.pauseP99Us,
      },
    })),
    scaling: report.scaling,
    startup: report.startup,
    ...(report.frameworkStartups
      ? { frameworkStartups: report.frameworkStartups }
      : {}),
  };
}

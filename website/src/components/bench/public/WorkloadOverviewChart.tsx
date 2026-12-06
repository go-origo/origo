import { useMemo, useState } from 'react';
import {
  Bar,
  BarChart,
  CartesianGrid,
  Cell,
  LabelList,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
} from 'recharts';
import type { PublicScenario } from '../types';
import {
  CARD_CLASS,
  PRIMARY_FRAMEWORK,
  TOOLTIP_SURFACE_CLASS,
  formatAllocs,
  formatBytes,
  formatLatencyMs,
  formatMultiplier,
  formatRps,
  formatRpsShort,
  formatUs,
  frameworkColor,
  sortFrameworks,
  useMounted,
} from '../format';
import { workloadMeta } from '../publicData';

export interface WorkloadOverviewChartProps {
  scenarios: PublicScenario[];
  allFrameworks: string[];
}

type MetricKey = 'rps' | 'p50' | 'p99' | 'mem';
type ScopeKey = 'all' | 'core';

interface ChartRow {
  label: string;
  fullLabel: string;
  tagline: string;
  endpoint: string;
  framework: string;
  value: number;
  valueLabel: string;
  color: string;
  scenario: PublicScenario;
}

function metricValue(s: PublicScenario, metric: MetricKey): number {
  switch (metric) {
    case 'rps':
      return s.throughput.rps.median;
    case 'p50':
      return s.latencyMs.p50;
    case 'p99':
      return s.latencyMs.p99;
    case 'mem':
      return s.memory.bytesPerReq;
  }
}

function formatMetricValue(val: number, metric: MetricKey): string {
  switch (metric) {
    case 'rps':
      return `${formatRpsShort(val)} req/s`;
    case 'p50':
    case 'p99':
      return formatLatencyMs(val);
    case 'mem':
      return formatBytes(val);
  }
}

function formatAxisTick(val: number, metric: MetricKey): string {
  switch (metric) {
    case 'rps':
      return formatRpsShort(val);
    case 'p50':
    case 'p99':
      return formatLatencyMs(val);
    case 'mem':
      return formatBytes(val);
  }
}

export function WorkloadOverviewChart({
  scenarios,
  allFrameworks,
}: WorkloadOverviewChartProps) {
  const mounted = useMounted();

  const closedScenarios = useMemo(() => {
    const closed = scenarios.filter((s) => s.mode === 'closed');
    return closed.length > 0 ? closed : scenarios;
  }, [scenarios]);

  const isMultiFramework = allFrameworks.length > 1;

  const workloads = useMemo(() => {
    const map = new Map<string, { id: string; label: string; shortLabel: string }>();
    for (const s of closedScenarios) {
      if (!map.has(s.id)) {
        const meta = workloadMeta(s);
        map.set(s.id, { id: s.id, label: meta.label, shortLabel: meta.shortLabel });
      }
    }
    return [...map.values()];
  }, [closedScenarios]);

  const [selectedWorkloadId, setSelectedWorkloadId] = useState<string>(
    () =>
      workloads.find((w) => w.id === 'http-get-param')?.id ??
      workloads[0]?.id ??
      '',
  );
  const [metric, setMetric] = useState<MetricKey>('rps');
  const [scopeOverride, setScopeOverride] = useState<ScopeKey | null>(null);

  const effectiveScope: ScopeKey =
    scopeOverride ?? (metric === 'rps' ? 'all' : 'core');

  const activeWorkloadId = workloads.some((w) => w.id === selectedWorkloadId)
    ? selectedWorkloadId
    : (workloads[0]?.id ?? '');

  const rows: ChartRow[] = useMemo(() => {
    if (isMultiFramework) {
      const entries = closedScenarios.filter((s) => s.id === activeWorkloadId);
      const lowerIsBetter = metric !== 'rps';
      return entries
        .map((s) => {
          const meta = workloadMeta(s);
          const value = metricValue(s, metric);
          return {
            label: s.framework,
            fullLabel: meta.label,
            tagline: meta.tagline,
            endpoint: `${s.method} ${s.path}`,
            framework: s.framework,
            value,
            valueLabel: formatMetricValue(value, metric),
            color: frameworkColor(s.framework, allFrameworks),
            scenario: s,
          };
        })
        .sort((a, b) => (lowerIsBetter ? a.value - b.value : b.value - a.value));
    }

    const primary = closedScenarios.filter((s) => {
      if (allFrameworks.length === 1 && s.framework !== allFrameworks[0]) return false;
      return true;
    });

    const filtered =
      effectiveScope === 'core'
        ? primary.filter((s) => workloadMeta(s).category !== 'payload')
        : primary;
    const pool = filtered.length > 0 ? filtered : primary;
    const lowerIsBetter = metric !== 'rps';

    return pool
      .map((s) => {
        const meta = workloadMeta(s);
        const value = metricValue(s, metric);
        return {
          label: meta.shortLabel,
          fullLabel: meta.label,
          tagline: meta.tagline,
          endpoint: `${s.method} ${s.path}`,
          framework: s.framework,
          value,
          valueLabel: formatMetricValue(value, metric),
          color:
            s.framework === PRIMARY_FRAMEWORK
              ? 'var(--bench-series-origo)'
              : frameworkColor(s.framework, allFrameworks),
          scenario: s,
        };
      })
      .sort((a, b) => (lowerIsBetter ? a.value - b.value : b.value - a.value));
  }, [
    isMultiFramework,
    closedScenarios,
    activeWorkloadId,
    metric,
    allFrameworks,
    effectiveScope,
  ]);

  const { leaderValue, baselineValue, baselineName } = useMemo(() => {
    if (!isMultiFramework || rows.length === 0) {
      return { leaderValue: undefined, baselineValue: undefined, baselineName: undefined };
    }
    const leader = rows[0]?.value;
    const sorted = sortFrameworks(rows.map((r) => r.framework));
    const baseFw = sorted.find((fw) => fw !== PRIMARY_FRAMEWORK && fw === 'net/http');
    const baseRow = baseFw ? rows.find((r) => r.framework === baseFw) : undefined;
    return {
      leaderValue: leader,
      baselineValue: baseRow?.value,
      baselineName: baseRow?.framework,
    };
  }, [isMultiFramework, rows]);

  if (rows.length === 0) return null;

  const chartHeight = Math.max(220, rows.length * 42 + 32);
  const metricOptions: { key: MetricKey; label: string }[] = isMultiFramework
    ? [
        { key: 'rps', label: 'Throughput (req/s)' },
        { key: 'p50', label: 'Median Latency' },
        { key: 'p99', label: 'p99 Latency' },
        { key: 'mem', label: 'Memory / req' },
      ]
    : [
        { key: 'rps', label: 'Throughput (req/s)' },
        { key: 'p50', label: 'Median Latency' },
        { key: 'mem', label: 'Memory / req' },
      ];

  const subtitle =
    metric === 'rps'
      ? 'Higher is better · compiled server binary under concurrent HTTP / MCP load'
      : 'Lower is better · measured end-to-end across routing, binding, validation, and encoding';

  return (
    <section
      className={CARD_CLASS}
      aria-label="Workload performance overview"
    >
      <div className="mb-4 flex flex-col gap-3 sm:flex-row sm:items-start sm:justify-between">
        <div className="min-w-0">
          <h3 className="m-0 text-sm font-semibold tracking-tight text-fd-foreground">
            {isMultiFramework ? 'Framework Comparison by Workload' : 'Performance by Workload'}
          </h3>
          <p className="m-0 mt-0.5 text-xs text-fd-muted-foreground">{subtitle}</p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          {!isMultiFramework && (
            <div
              className="inline-flex rounded-lg border border-fd-border bg-fd-background p-0.5 text-xs"
              role="group"
              aria-label="Workload scope"
            >
              {(
                [
                  { key: 'all', label: 'All workloads' },
                  { key: 'core', label: 'Core routes' },
                ] as const
              ).map((opt) => (
                <button
                  key={opt.key}
                  type="button"
                  onClick={() => setScopeOverride(opt.key)}
                  aria-pressed={effectiveScope === opt.key}
                  className={`cursor-pointer rounded-md px-2.5 py-1 font-medium transition-colors ${
                    effectiveScope === opt.key
                      ? 'bg-fd-secondary text-fd-secondary-foreground'
                      : 'text-fd-muted-foreground hover:text-fd-foreground'
                  }`}
                >
                  {opt.label}
                </button>
              ))}
            </div>
          )}

          <div
            className="inline-flex flex-wrap rounded-lg border border-fd-border bg-fd-background p-0.5 text-xs"
            role="group"
            aria-label="Displayed metric"
          >
            {metricOptions.map((opt) => (
              <button
                key={opt.key}
                type="button"
                onClick={() => setMetric(opt.key)}
                aria-pressed={metric === opt.key}
                className={`cursor-pointer rounded-md px-2.5 py-1 font-medium transition-colors ${
                  metric === opt.key
                    ? 'bg-fd-primary text-fd-primary-foreground'
                    : 'text-fd-muted-foreground hover:text-fd-foreground'
                }`}
              >
                {opt.label}
              </button>
            ))}
          </div>
        </div>
      </div>

      {isMultiFramework && workloads.length > 1 && (
        <div
          className="mb-3 flex flex-wrap gap-1.5"
          role="group"
          aria-label="Select workload"
        >
          {workloads.map((w) => (
            <button
              key={w.id}
              type="button"
              onClick={() => setSelectedWorkloadId(w.id)}
              aria-pressed={activeWorkloadId === w.id}
              className={`cursor-pointer rounded-md border px-2.5 py-1 text-xs font-medium transition-colors ${
                activeWorkloadId === w.id
                  ? 'border-fd-primary bg-fd-primary text-fd-primary-foreground'
                  : 'border-fd-border bg-fd-background text-fd-muted-foreground hover:text-fd-foreground'
              }`}
            >
              {w.shortLabel}
            </button>
          ))}
        </div>
      )}

      <div className="w-full min-w-0" style={{ height: chartHeight }}>
        {mounted ? (
          <ResponsiveContainer width="100%" height="100%">
            <BarChart
              data={rows}
              layout="vertical"
              margin={{ top: 4, right: 92, left: 4, bottom: 4 }}
            >
              <CartesianGrid
                stroke="var(--bench-grid)"
                strokeDasharray="3 3"
                horizontal={false}
              />
              <XAxis
                type="number"
                tickFormatter={(v: number) => formatAxisTick(v, metric)}
                stroke="var(--bench-axis)"
                tick={{ fontSize: 11, fill: 'var(--bench-axis)' }}
              />
              <YAxis
                type="category"
                dataKey="label"
                width={118}
                stroke="var(--bench-axis)"
                tick={{ fontSize: 12, fill: 'var(--bench-axis)' }}
                interval={0}
              />
              <Tooltip
                cursor={{ fill: 'var(--bench-grid)' }}
                content={({ active, payload }) => {
                  if (!active || !payload || payload.length === 0) return null;
                  const row = payload[0]?.payload as ChartRow | undefined;
                  if (!row) return null;
                  const s = row.scenario;
                  const lowerIsBetter = metric !== 'rps';
                  const vsLeader = isMultiFramework
                    ? formatMultiplier(row.value, leaderValue, lowerIsBetter)
                    : null;
                  const vsBase =
                    isMultiFramework && baselineName && row.framework !== baselineName
                      ? formatMultiplier(row.value, baselineValue, lowerIsBetter)
                      : null;

                  return (
                    <div className={TOOLTIP_SURFACE_CLASS}>
                      <div className="font-semibold text-fd-foreground">
                        {isMultiFramework ? `${row.framework} · ${row.fullLabel}` : row.fullLabel}
                      </div>
                      {row.tagline && (
                        <div className="mt-0.5 text-[11px] text-fd-muted-foreground">
                          {row.tagline}
                        </div>
                      )}
                      <div className="mt-0.5 font-mono text-[10px] text-fd-muted-foreground">
                        {row.endpoint}
                      </div>

                      <div className="mt-2 space-y-1 border-t border-fd-border pt-1.5 font-mono text-[11px] tabular-nums">
                        <div className="flex justify-between gap-5">
                          <span className="text-fd-muted-foreground">Throughput</span>
                          <span className="font-semibold text-fd-foreground">
                            {formatRps(s.throughput.rps.median)}
                          </span>
                        </div>
                        <div className="flex justify-between gap-5">
                          <span className="text-fd-muted-foreground">p50 / p90 / p95 / p99</span>
                          <span>
                            {formatLatencyMs(s.latencyMs.p50)} / {formatLatencyMs(s.latencyMs.p90)} /{' '}
                            {formatLatencyMs(s.latencyMs.p95)} / {formatLatencyMs(s.latencyMs.p99)}
                          </span>
                        </div>
                        <div className="flex justify-between gap-5">
                          <span className="text-fd-muted-foreground">Min / Mean / Max</span>
                          <span>
                            {formatLatencyMs(s.latencyMs.min)} / {formatLatencyMs(s.latencyMs.mean)} /{' '}
                            {formatLatencyMs(s.latencyMs.max)}
                          </span>
                        </div>
                        <div className="flex justify-between gap-5">
                          <span className="text-fd-muted-foreground">Memory / req</span>
                          <span>
                            {formatBytes(s.memory.bytesPerReq)} ({formatAllocs(s.memory.allocsPerReq)}{' '}
                            allocs)
                          </span>
                        </div>
                        <div className="flex justify-between gap-5">
                          <span className="text-fd-muted-foreground">CPU / req</span>
                          <span>{formatUs(s.cpu.usPerReq)}</span>
                        </div>
                        {(vsLeader || vsBase) && (
                          <div className="flex justify-between gap-5 border-t border-fd-border pt-1 text-fd-muted-foreground">
                            <span>Comparison</span>
                            <span className="text-fd-foreground">
                              {[
                                vsLeader ? `${vsLeader} vs fastest` : null,
                                vsBase ? `${vsBase} vs ${baselineName}` : null,
                              ]
                                .filter(Boolean)
                                .join(' · ')}
                            </span>
                          </div>
                        )}
                      </div>
                    </div>
                  );
                }}
              />
              <Bar
                dataKey="value"
                radius={[0, 6, 6, 0]}
                maxBarSize={26}
                isAnimationActive={false}
              >
                {rows.map((entry) => (
                  <Cell
                    key={`${entry.scenario.id}::${entry.framework}`}
                    fill={entry.color}
                    fillOpacity={entry.framework === PRIMARY_FRAMEWORK ? 0.9 : 0.78}
                  />
                ))}
                <LabelList
                  dataKey="valueLabel"
                  position="right"
                  style={{
                    fontSize: 11,
                    fill: 'var(--bench-axis)',
                    fontFamily: 'ui-monospace, SFMono-Regular, Menlo, monospace',
                  }}
                />
              </Bar>
            </BarChart>
          </ResponsiveContainer>
        ) : (
          <div className="flex h-full items-center justify-center rounded-lg border border-dashed border-fd-border text-xs text-fd-muted-foreground">
            Loading workload chart…
          </div>
        )}
      </div>
    </section>
  );
}

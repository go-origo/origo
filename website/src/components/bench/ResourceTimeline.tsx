import { useEffect, useMemo, useState } from 'react';
import {
  Area,
  CartesianGrid,
  ComposedChart,
  Legend,
  Line,
  ResponsiveContainer,
  Scatter,
  Tooltip,
  XAxis,
  YAxis,
} from 'recharts';
import type { Scenario } from './types';
import {
  CARD_CLASS,
  PRIMARY_FRAMEWORK,
  TOOLTIP_SURFACE_CLASS,
  formatBytes,
  formatRps,
  formatUs,
  frameworkColor,
  sortFrameworks,
  useMounted,
} from './format';

export interface ResourceTimelineProps {
  scenarios: Scenario[];
  allFrameworks?: string[];
}

interface TimelineRow {
  tSec: number;
  cpuCores: number;
  rssMiB: number;
  heapMiB: number;
  rssBytes: number;
  heapBytes: number;
  goroutines: number;
  rps?: number;
  gcMarkerMiB?: number;
  gcPausesUs?: number[];
}

export function ResourceTimeline({ scenarios, allFrameworks }: ResourceTimelineProps) {
  const mounted = useMounted();
  const frameworks = useMemo(
    () => sortFrameworks(scenarios.map((s) => s.framework)),
    [scenarios],
  );
  const [selectedFw, setSelectedFw] = useState<string>(
    frameworks[0] ?? PRIMARY_FRAMEWORK,
  );

  useEffect(() => {
    if (!frameworks.includes(selectedFw)) {
      setSelectedFw(frameworks[0] ?? PRIMARY_FRAMEWORK);
    }
  }, [frameworks, selectedFw]);

  const activeScenario =
    scenarios.find((s) => s.framework === selectedFw) ?? scenarios[0];

  const rows: TimelineRow[] = useMemo(() => {
    if (!activeScenario) return [];
    return activeScenario.timeline.map((s) => {
      const rssMiB = s.rssBytes / (1024 * 1024);
      const heapMiB = s.heapBytes / (1024 * 1024);
      const hasGC = Boolean(s.gcPauseUs && s.gcPauseUs.length > 0);
      return {
        tSec: Number((s.tMs / 1000).toFixed(2)),
        cpuCores: s.cpuCores,
        rssMiB: Number(rssMiB.toFixed(2)),
        heapMiB: Number(heapMiB.toFixed(2)),
        rssBytes: s.rssBytes,
        heapBytes: s.heapBytes,
        goroutines: s.goroutines,
        rps: s.rps,
        gcMarkerMiB: hasGC ? Number(heapMiB.toFixed(2)) : undefined,
        gcPausesUs: hasGC ? s.gcPauseUs : undefined,
      };
    });
  }, [activeScenario]);

  const cpuColor = frameworkColor(activeScenario?.framework ?? PRIMARY_FRAMEWORK, allFrameworks);

  return (
    <section
      className={CARD_CLASS}
      aria-label={`CPU, memory, and GC pause timeline for ${activeScenario?.title ?? 'scenario'}`}
    >
      <div className="mb-3 flex flex-wrap items-start justify-between gap-2">
        <div className="min-w-0">
          <h3 className="m-0 text-sm font-semibold tracking-tight text-fd-foreground">
            Resource &amp; GC Timeline
          </h3>
          <p className="m-0 mt-0.5 text-xs text-fd-muted-foreground">
            Median run sampled every ~100 ms: RSS &amp; heap (left, MiB), CPU cores (right), and GC pause markers
          </p>
        </div>
        {frameworks.length > 1 && (
          <div
            className="inline-flex rounded-lg border border-fd-border bg-fd-background p-0.5 text-xs"
            role="group"
            aria-label="Timeline framework"
          >
            {frameworks.map((fw) => (
              <button
                key={fw}
                type="button"
                onClick={() => setSelectedFw(fw)}
                aria-pressed={selectedFw === fw}
                className={`cursor-pointer rounded-md px-2.5 py-1 font-medium transition-colors ${
                  selectedFw === fw
                    ? 'bg-fd-primary text-fd-primary-foreground'
                    : 'text-fd-muted-foreground hover:text-fd-foreground'
                }`}
              >
                {fw}
              </button>
            ))}
          </div>
        )}
      </div>

      <div className="h-[310px] w-full min-w-0">
        {mounted && rows.length > 0 ? (
          <ResponsiveContainer width="100%" height="100%">
            <ComposedChart data={rows} margin={{ top: 10, right: 12, left: 4, bottom: 8 }}>
              <CartesianGrid stroke="var(--bench-grid)" strokeDasharray="3 3" />
              <XAxis
                dataKey="tSec"
                type="number"
                domain={['dataMin', 'dataMax']}
                tickFormatter={(v: number) => `${v}s`}
                stroke="var(--bench-axis)"
                tick={{ fontSize: 11, fill: 'var(--bench-axis)' }}
              />
              <YAxis
                yAxisId="mem"
                tickFormatter={(v: number) => `${Math.round(v)} MiB`}
                stroke="var(--bench-axis)"
                tick={{ fontSize: 11, fill: 'var(--bench-axis)' }}
                width={62}
              />
              <YAxis
                yAxisId="cpu"
                orientation="right"
                tickFormatter={(v: number) => `${v.toFixed(1)}c`}
                stroke="var(--bench-axis)"
                tick={{ fontSize: 11, fill: 'var(--bench-axis)' }}
                width={46}
              />
              <Tooltip
                content={({ active, payload }) => {
                  if (!active || !payload || payload.length === 0) return null;
                  const row = payload[0]?.payload as TimelineRow | undefined;
                  if (!row) return null;
                  return (
                    <div className={TOOLTIP_SURFACE_CLASS}>
                      <div className="mb-1.5 font-mono font-semibold text-fd-foreground">
                        t = {row.tSec.toFixed(1)}s
                      </div>
                      <div className="space-y-1 font-mono text-[11px]">
                        <div className="flex justify-between gap-4">
                          <span className="text-fd-muted-foreground">CPU</span>
                          <span>{row.cpuCores.toFixed(2)} cores</span>
                        </div>
                        <div className="flex justify-between gap-4">
                          <span className="text-fd-muted-foreground">RSS</span>
                          <span>{formatBytes(row.rssBytes)}</span>
                        </div>
                        <div className="flex justify-between gap-4">
                          <span className="text-fd-muted-foreground">Heap in-use</span>
                          <span>{formatBytes(row.heapBytes)}</span>
                        </div>
                        <div className="flex justify-between gap-4">
                          <span className="text-fd-muted-foreground">Goroutines</span>
                          <span>{row.goroutines}</span>
                        </div>
                        {row.rps !== undefined && (
                          <div className="flex justify-between gap-4">
                            <span className="text-fd-muted-foreground">Window RPS</span>
                            <span>{formatRps(row.rps)}</span>
                          </div>
                        )}
                        {row.gcPausesUs && row.gcPausesUs.length > 0 && (
                          <div className="mt-1 border-t border-fd-border pt-1 text-fd-foreground">
                            GC pause:{' '}
                            {row.gcPausesUs.map((u) => formatUs(u)).join(', ')}
                          </div>
                        )}
                      </div>
                    </div>
                  );
                }}
              />
              <Legend wrapperStyle={{ fontSize: '11px', paddingTop: '6px' }} />
              <Area
                yAxisId="mem"
                type="monotone"
                dataKey="heapMiB"
                name="Heap (MiB)"
                stroke="var(--bench-series-1)"
                fill="var(--bench-series-1)"
                fillOpacity={0.14}
                strokeWidth={1.75}
                isAnimationActive={false}
              />
              <Line
                yAxisId="mem"
                type="monotone"
                dataKey="rssMiB"
                name="RSS (MiB)"
                stroke="var(--bench-series-3)"
                strokeWidth={1.75}
                dot={false}
                isAnimationActive={false}
              />
              <Line
                yAxisId="cpu"
                type="monotone"
                dataKey="cpuCores"
                name="CPU (cores)"
                stroke={cpuColor}
                strokeWidth={2}
                dot={false}
                isAnimationActive={false}
              />
              <Scatter
                yAxisId="mem"
                dataKey="gcMarkerMiB"
                name="GC pause"
                fill="var(--bench-series-4)"
                isAnimationActive={false}
              />
            </ComposedChart>
          </ResponsiveContainer>
        ) : (
          <div className="flex h-full items-center justify-center rounded-lg border border-dashed border-fd-border text-xs text-fd-muted-foreground">
            {rows.length === 0 ? 'No timeline samples available' : 'Loading resource timeline…'}
          </div>
        )}
      </div>

      {activeScenario && (
        <div className="mt-3 flex flex-wrap gap-x-5 gap-y-1 border-t border-fd-border pt-2.5 text-xs text-fd-muted-foreground">
          <span>
            GC cycles: <strong className="font-mono text-fd-foreground">{activeScenario.gc.cycles}</strong>
          </span>
          <span>
            GC pause p50/p99/max:{' '}
            <strong className="font-mono text-fd-foreground">
              {formatUs(activeScenario.gc.pauseP50Us)} / {formatUs(activeScenario.gc.pauseP99Us)} /{' '}
              {formatUs(activeScenario.gc.pauseMaxUs)}
            </strong>
          </span>
          <span>
            Goroutines:{' '}
            <strong className="font-mono text-fd-foreground">
              {activeScenario.goroutines.min}–{activeScenario.goroutines.max}
            </strong>
          </span>
          <span>
            FDs:{' '}
            <strong className="font-mono text-fd-foreground">
              {activeScenario.fds.min}–{activeScenario.fds.max}
            </strong>
          </span>
        </div>
      )}
    </section>
  );
}

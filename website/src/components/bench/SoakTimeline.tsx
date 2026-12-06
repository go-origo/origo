import { useMemo } from 'react';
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
import type { Sample, Soak } from './types';
import {
  CARD_CLASS,
  TOOLTIP_SURFACE_CLASS,
  formatBytes,
  formatRps,
  formatUs,
  useMounted,
} from './format';

export interface SoakTimelineProps {
  soak?: Soak;
}

interface SoakRow {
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

function formatElapsed(tSec: number): string {
  const totalSec = Math.max(0, Math.round(tSec));
  const mins = Math.floor(totalSec / 60);
  const secs = totalSec % 60;
  return `${mins}:${secs.toString().padStart(2, '0')}`;
}

function downsampleTimeline(samples: Sample[], maxPoints = 400): Sample[] {
  if (samples.length <= maxPoints) return samples;
  const stride = Math.max(1, Math.ceil(samples.length / maxPoints));
  const out: Sample[] = [];
  for (let i = 0; i < samples.length; i++) {
    const s = samples[i];
    if (
      i === 0 ||
      i === samples.length - 1 ||
      i % stride === 0 ||
      (s.gcPauseUs && s.gcPauseUs.length > 0)
    ) {
      out.push(s);
    }
  }
  return out;
}

export function SoakTimeline({ soak }: SoakTimelineProps) {
  const mounted = useMounted();

  const { rows, summary } = useMemo(() => {
    if (!soak || soak.timeline.length === 0) {
      return { rows: [] as SoakRow[], summary: null };
    }

    const full = soak.timeline;
    const firstRss = full[0].rssBytes;
    const lastRss = full[full.length - 1].rssBytes;
    let maxHeap = 0;
    let minGor = Number.POSITIVE_INFINITY;
    let maxGor = 0;

    for (const s of full) {
      if (s.heapBytes > maxHeap) maxHeap = s.heapBytes;
      if (s.goroutines < minGor) minGor = s.goroutines;
      if (s.goroutines > maxGor) maxGor = s.goroutines;
    }

    const sampled = downsampleTimeline(full);
    const chartRows: SoakRow[] = sampled.map((s) => {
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

    return {
      rows: chartRows,
      summary: {
        firstRss,
        lastRss,
        rssDelta: lastRss - firstRss,
        maxHeap,
        minGor: Number.isFinite(minGor) ? minGor : 0,
        maxGor,
        rawCount: full.length,
        shownCount: sampled.length,
      },
    };
  }, [soak]);

  if (!soak || rows.length === 0 || !summary) return null;

  const deltaSign = summary.rssDelta > 0 ? '+' : summary.rssDelta < 0 ? '-' : '';
  const deltaLabel = `${deltaSign}${formatBytes(Math.abs(summary.rssDelta))}`;

  return (
    <section
      className={CARD_CLASS}
      aria-label={`Soak timeline for ${soak.scenario}`}
    >
      <div className="mb-3 flex flex-wrap items-start justify-between gap-2">
        <div className="min-w-0">
          <h3 className="m-0 text-sm font-semibold tracking-tight text-fd-foreground">
            Soak Stability Timeline
          </h3>
          <p className="m-0 mt-0.5 text-xs text-fd-muted-foreground">
            Sustained load on <code className="text-[11px]">{soak.scenario}</code> for{' '}
            <code className="text-[11px]">{soak.duration}</code>
            {summary.rawCount > summary.shownCount
              ? ` (showing ${summary.shownCount} of ${summary.rawCount.toLocaleString()} samples)`
              : ''}
          </p>
        </div>

        <div className="flex flex-wrap gap-3 text-xs text-fd-muted-foreground">
          <span>
            RSS:{' '}
            <strong className="font-mono text-fd-foreground">
              {formatBytes(summary.firstRss)} → {formatBytes(summary.lastRss)} ({deltaLabel})
            </strong>
          </span>
          <span>
            Heap peak:{' '}
            <strong className="font-mono text-fd-foreground">
              {formatBytes(summary.maxHeap)}
            </strong>
          </span>
          <span>
            Goroutines:{' '}
            <strong className="font-mono text-fd-foreground">
              {summary.minGor}–{summary.maxGor}
            </strong>
          </span>
        </div>
      </div>

      <div className="h-[300px] w-full min-w-0">
        {mounted ? (
          <ResponsiveContainer width="100%" height="100%">
            <ComposedChart data={rows} margin={{ top: 10, right: 12, left: 4, bottom: 8 }}>
              <CartesianGrid stroke="var(--bench-grid)" strokeDasharray="3 3" />
              <XAxis
                dataKey="tSec"
                type="number"
                domain={['dataMin', 'dataMax']}
                tickFormatter={formatElapsed}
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
                  const row = payload[0]?.payload as SoakRow | undefined;
                  if (!row) return null;
                  return (
                    <div className={TOOLTIP_SURFACE_CLASS}>
                      <div className="mb-1.5 font-mono font-semibold text-fd-foreground">
                        t = {formatElapsed(row.tSec)}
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
                stroke="var(--bench-series-origo)"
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
            Loading soak timeline…
          </div>
        )}
      </div>
    </section>
  );
}

import { useMemo, useState } from 'react';
import {
  CartesianGrid,
  Legend,
  Line,
  LineChart,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
} from 'recharts';
import type { Scenario } from './types';
import {
  CARD_CLASS,
  HDR_TICKS,
  TOOLTIP_SURFACE_CLASS,
  formatLatencyMs,
  frameworkColor,
  ninesTickLabel,
  percentileToNines,
  sortFrameworks,
  useMounted,
} from './format';

export interface LatencyPercentilesProps {
  /** All framework entries sharing the selected scenario. */
  scenarios: Scenario[];
  allFrameworks?: string[];
}

interface HdrPoint {
  p: number;
  nines: number;
  [framework: string]: number;
}

export function LatencyPercentiles({ scenarios, allFrameworks }: LatencyPercentilesProps) {
  const mounted = useMounted();
  const [logScale, setLogScale] = useState(true);

  const frameworks = useMemo(
    () => sortFrameworks(scenarios.map((s) => s.framework)),
    [scenarios],
  );

  const { data, maxNines } = useMemo(() => {
    const byP = new Map<number, HdrPoint>();
    let highestNines = 4;

    for (const sc of scenarios) {
      for (const pt of sc.percentiles) {
        if (pt.p < 50) continue; // Focus HDR plot on p50..p99.99+
        const nines = percentileToNines(pt.p);
        if (nines > highestNines) highestNines = nines;
        const existing = byP.get(pt.p) ?? { p: pt.p, nines };
        existing[sc.framework] = Math.max(0.001, pt.ms);
        byP.set(pt.p, existing);
      }
    }

    const sorted = [...byP.values()].sort((a, b) => a.p - b.p);
    return { data: sorted, maxNines: Math.min(4.2, Math.max(3, highestNines)) };
  }, [scenarios]);

  const title = scenarios[0]?.title ?? 'Scenario';

  return (
    <section
      className={CARD_CLASS}
      aria-label={`HDR latency percentile distribution for ${title}`}
    >
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
        <div className="min-w-0">
          <h3 className="m-0 text-sm font-semibold tracking-tight text-fd-foreground">
            Latency Percentiles (HDR)
          </h3>
          <p className="m-0 mt-0.5 text-xs text-fd-muted-foreground">
            Log-nines percentile axis (p50 to p99.99) — lower is better
          </p>
        </div>
        <div
          className="inline-flex rounded-lg border border-fd-border bg-fd-background p-0.5 text-xs"
          role="group"
          aria-label="Y-axis scale"
        >
          <button
            type="button"
            onClick={() => setLogScale(false)}
            aria-pressed={!logScale}
            className={`cursor-pointer rounded-md px-2.5 py-1 font-medium transition-colors ${
              !logScale
                ? 'bg-fd-primary text-fd-primary-foreground'
                : 'text-fd-muted-foreground hover:text-fd-foreground'
            }`}
          >
            Linear
          </button>
          <button
            type="button"
            onClick={() => setLogScale(true)}
            aria-pressed={logScale}
            className={`cursor-pointer rounded-md px-2.5 py-1 font-medium transition-colors ${
              logScale
                ? 'bg-fd-primary text-fd-primary-foreground'
                : 'text-fd-muted-foreground hover:text-fd-foreground'
            }`}
          >
            Log Y
          </button>
        </div>
      </div>

      <div className="h-[290px] w-full min-w-0">
        {mounted && data.length > 0 ? (
          <ResponsiveContainer width="100%" height="100%">
            <LineChart data={data} margin={{ top: 10, right: 24, left: 4, bottom: 8 }}>
              <CartesianGrid stroke="var(--bench-grid)" strokeDasharray="3 3" />
              <XAxis
                dataKey="nines"
                type="number"
                domain={[HDR_TICKS[0].nines, maxNines]}
                ticks={HDR_TICKS.filter((t) => t.nines <= maxNines + 0.05).map((t) => t.nines)}
                tickFormatter={ninesTickLabel}
                stroke="var(--bench-axis)"
                tick={{ fontSize: 11, fill: 'var(--bench-axis)' }}
              />
              <YAxis
                scale={logScale ? 'log' : 'linear'}
                domain={logScale ? ['auto', 'auto'] : [0, 'auto']}
                allowDataOverflow={logScale}
                tickFormatter={(v: number) => formatLatencyMs(v)}
                stroke="var(--bench-axis)"
                tick={{ fontSize: 11, fill: 'var(--bench-axis)' }}
                width={64}
              />
              <Tooltip
                content={({ active, payload }) => {
                  if (!active || !payload || payload.length === 0) return null;
                  const row = payload[0]?.payload as HdrPoint | undefined;
                  if (!row) return null;
                  return (
                    <div className={TOOLTIP_SURFACE_CLASS}>
                      <div className="mb-1 font-mono font-semibold text-fd-foreground">
                        p{row.p}
                      </div>
                      <div className="space-y-1">
                        {payload.map((entry) => {
                          const fw = String(entry.dataKey ?? entry.name);
                          const val = typeof entry.value === 'number' ? entry.value : Number(entry.value);
                          return (
                            <div key={fw} className="flex items-center justify-between gap-4">
                              <span className="inline-flex items-center gap-1.5">
                                <span
                                  className="inline-block size-2 rounded-full"
                                  style={{ background: entry.color }}
                                />
                                <span>{fw}</span>
                              </span>
                              <span className="font-mono font-medium">
                                {formatLatencyMs(val)}
                              </span>
                            </div>
                          );
                        })}
                      </div>
                    </div>
                  );
                }}
              />
              <Legend
                wrapperStyle={{ fontSize: '12px', paddingTop: '6px' }}
                iconType="plainline"
              />
              {frameworks.map((fw) => (
                <Line
                  key={fw}
                  type="monotone"
                  dataKey={fw}
                  name={fw}
                  stroke={frameworkColor(fw, allFrameworks)}
                  strokeWidth={fw === 'origo' ? 2.4 : 2}
                  strokeDasharray={fw === 'net/http' ? '5 4' : undefined}
                  dot={{ r: 2.5 }}
                  activeDot={{ r: 4.5 }}
                  isAnimationActive={false}
                />
              ))}
            </LineChart>
          </ResponsiveContainer>
        ) : (
          <div className="flex h-full items-center justify-center rounded-lg border border-dashed border-fd-border text-xs text-fd-muted-foreground">
            {data.length === 0 ? 'No percentile data available' : 'Loading percentile chart…'}
          </div>
        )}
      </div>
    </section>
  );
}

import { useEffect, useMemo, useState } from 'react';
import {
  CartesianGrid,
  ComposedChart,
  Legend,
  Line,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
} from 'recharts';
import type { ScalingPoint } from './types';
import {
  CARD_CLASS,
  TOOLTIP_SURFACE_CLASS,
  formatLatencyMs,
  formatRps,
  formatRpsShort,
  frameworkColor,
  sortFrameworks,
  useMounted,
} from './format';

export interface ScalingChartProps {
  points: ScalingPoint[];
  preferredScenarioId?: string;
  scenarioTitles?: Record<string, string>;
  allFrameworks?: string[];
}

interface ScalingRow {
  concurrency: number;
  [metricKey: string]: number;
}

export function ScalingChart({
  points,
  preferredScenarioId,
  scenarioTitles,
  allFrameworks,
}: ScalingChartProps) {
  const mounted = useMounted();
  const [showP99, setShowP99] = useState(true);

  const scenarioIds = useMemo(() => {
    const seen = new Set<string>();
    for (const p of points) seen.add(p.scenario);
    return [...seen];
  }, [points]);

  const [selectedScenario, setSelectedScenario] = useState<string>(
    () =>
      (preferredScenarioId && scenarioIds.includes(preferredScenarioId)
        ? preferredScenarioId
        : scenarioIds[0]) ?? '',
  );

  useEffect(() => {
    if (preferredScenarioId && scenarioIds.includes(preferredScenarioId)) {
      setSelectedScenario(preferredScenarioId);
    } else if (!scenarioIds.includes(selectedScenario) && scenarioIds[0]) {
      setSelectedScenario(scenarioIds[0]);
    }
  }, [preferredScenarioId, scenarioIds, selectedScenario]);

  const { data, frameworks, concurrencies } = useMemo(() => {
    const filtered = points.filter((p) => p.scenario === selectedScenario);
    const fws = sortFrameworks([...new Set(filtered.map((p) => p.framework))]);
    const byConc = new Map<number, ScalingRow>();
    for (const p of filtered) {
      const row = byConc.get(p.concurrency) ?? { concurrency: p.concurrency };
      row[`rps:${p.framework}`] = p.rps;
      row[`p99:${p.framework}`] = p.p99Ms;
      byConc.set(p.concurrency, row);
    }
    const rows = [...byConc.values()].sort((a, b) => a.concurrency - b.concurrency);
    return {
      data: rows,
      frameworks: fws,
      concurrencies: rows.map((r) => r.concurrency),
    };
  }, [points, selectedScenario]);

  if (scenarioIds.length === 0) return null;

  return (
    <section
      className={CARD_CLASS}
      aria-label={`Concurrency scaling chart for ${selectedScenario}`}
    >
      <div className="mb-3 flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          <h3 className="m-0 text-sm font-semibold tracking-tight text-fd-foreground">
            Concurrency Scaling
          </h3>
          <p className="m-0 mt-0.5 text-xs text-fd-muted-foreground">
            Throughput (solid, left axis) and p99 latency (dashed, right axis) across log-spaced concurrency
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <div className="flex flex-wrap gap-1" role="group" aria-label="Scaling scenario">
            {scenarioIds.map((id) => (
              <button
                key={id}
                type="button"
                onClick={() => setSelectedScenario(id)}
                aria-pressed={selectedScenario === id}
                className={`cursor-pointer rounded-md border px-2.5 py-1 text-xs font-medium transition-colors ${
                  selectedScenario === id
                    ? 'border-fd-primary bg-fd-primary text-fd-primary-foreground'
                    : 'border-fd-border bg-fd-background text-fd-muted-foreground hover:text-fd-foreground'
                }`}
              >
                {scenarioTitles?.[id] ?? id}
              </button>
            ))}
          </div>
          <button
            type="button"
            onClick={() => setShowP99((v) => !v)}
            aria-pressed={showP99}
            className={`cursor-pointer rounded-md border px-2.5 py-1 text-xs font-medium transition-colors ${
              showP99
                ? 'border-fd-border bg-fd-secondary text-fd-secondary-foreground'
                : 'border-fd-border bg-fd-background text-fd-muted-foreground'
            }`}
          >
            {showP99 ? 'Hide p99' : 'Show p99'}
          </button>
        </div>
      </div>

      <div className="h-[310px] w-full min-w-0">
        {mounted && data.length > 0 ? (
          <ResponsiveContainer width="100%" height="100%">
            <ComposedChart data={data} margin={{ top: 10, right: 12, left: 4, bottom: 8 }}>
              <CartesianGrid stroke="var(--bench-grid)" strokeDasharray="3 3" />
              <XAxis
                dataKey="concurrency"
                type="number"
                scale="log"
                domain={['dataMin', 'dataMax']}
                ticks={concurrencies}
                tickFormatter={(v: number) => `c=${v}`}
                stroke="var(--bench-axis)"
                tick={{ fontSize: 11, fill: 'var(--bench-axis)' }}
              />
              <YAxis
                yAxisId="rps"
                tickFormatter={(v: number) => formatRpsShort(v)}
                stroke="var(--bench-axis)"
                tick={{ fontSize: 11, fill: 'var(--bench-axis)' }}
                width={56}
              />
              {showP99 && (
                <YAxis
                  yAxisId="p99"
                  orientation="right"
                  tickFormatter={(v: number) => formatLatencyMs(v)}
                  stroke="var(--bench-axis)"
                  tick={{ fontSize: 11, fill: 'var(--bench-axis)' }}
                  width={62}
                />
              )}
              <Tooltip
                content={({ active, payload }) => {
                  if (!active || !payload || payload.length === 0) return null;
                  const row = payload[0]?.payload as ScalingRow | undefined;
                  if (!row) return null;
                  return (
                    <div className={TOOLTIP_SURFACE_CLASS}>
                      <div className="mb-1.5 font-mono font-semibold text-fd-foreground">
                        Concurrency: {row.concurrency}
                      </div>
                      <div className="space-y-1.5">
                        {frameworks.map((fw) => {
                          const rps = row[`rps:${fw}`];
                          const p99 = row[`p99:${fw}`];
                          if (rps === undefined) return null;
                          return (
                            <div key={fw} className="space-y-0.5">
                              <div className="flex items-center gap-1.5 font-medium">
                                <span
                                  className="inline-block size-2 rounded-full"
                                  style={{ background: frameworkColor(fw, allFrameworks) }}
                                />
                                <span>{fw}</span>
                              </div>
                              <div className="flex justify-between gap-4 pl-3.5 font-mono text-[11px] text-fd-muted-foreground">
                                <span>{formatRps(rps)}</span>
                                {p99 !== undefined && <span>p99 {formatLatencyMs(p99)}</span>}
                              </div>
                            </div>
                          );
                        })}
                      </div>
                    </div>
                  );
                }}
              />
              <Legend wrapperStyle={{ fontSize: '11px', paddingTop: '6px' }} />
              {frameworks.map((fw) => {
                const color = frameworkColor(fw, allFrameworks);
                return (
                  <Line
                    key={`rps:${fw}`}
                    yAxisId="rps"
                    type="monotone"
                    dataKey={`rps:${fw}`}
                    name={`${fw} req/s`}
                    stroke={color}
                    strokeWidth={fw === 'origo' ? 2.4 : 2}
                    dot={{ r: 3 }}
                    activeDot={{ r: 5 }}
                    isAnimationActive={false}
                  />
                );
              })}
              {showP99 &&
                frameworks.map((fw) => {
                  const color = frameworkColor(fw, allFrameworks);
                  return (
                    <Line
                      key={`p99:${fw}`}
                      yAxisId="p99"
                      type="monotone"
                      dataKey={`p99:${fw}`}
                      name={`${fw} p99`}
                      stroke={color}
                      strokeWidth={1.6}
                      strokeDasharray="4 4"
                      strokeOpacity={0.8}
                      dot={{ r: 2.5 }}
                      activeDot={{ r: 4 }}
                      isAnimationActive={false}
                    />
                  );
                })}
            </ComposedChart>
          </ResponsiveContainer>
        ) : (
          <div className="flex h-full items-center justify-center rounded-lg border border-dashed border-fd-border text-xs text-fd-muted-foreground">
            Loading scaling chart…
          </div>
        )}
      </div>
    </section>
  );
}

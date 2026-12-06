import { useEffect, useMemo, useState } from 'react';
import {
  Bar,
  BarChart,
  CartesianGrid,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
} from 'recharts';
import type { Scenario } from './types';
import {
  CARD_CLASS,
  PRIMARY_FRAMEWORK,
  TOOLTIP_SURFACE_CLASS,
  formatCount,
  formatLatencyMs,
  formatPercent,
  frameworkColor,
  sortFrameworks,
  useMounted,
} from './format';

export interface LatencyHistogramProps {
  scenarios: Scenario[];
  allFrameworks?: string[];
}

interface BucketRow {
  label: string;
  rangeLabel: string;
  leMs: number;
  count: number;
  share: number;
}

export function LatencyHistogram({ scenarios, allFrameworks }: LatencyHistogramProps) {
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

  const rows: BucketRow[] = useMemo(() => {
    if (!activeScenario) return [];
    const total = activeScenario.histogram.reduce((acc, b) => acc + b.count, 0) || 1;
    let prev = 0;
    return activeScenario.histogram.map((b) => {
      const rangeLabel = `${formatLatencyMs(prev)} – ${formatLatencyMs(b.leMs)}`;
      prev = b.leMs;
      return {
        label: `≤${formatLatencyMs(b.leMs)}`,
        rangeLabel,
        leMs: b.leMs,
        count: b.count,
        share: b.count / total,
      };
    });
  }, [activeScenario]);

  const fill = frameworkColor(activeScenario?.framework ?? PRIMARY_FRAMEWORK, allFrameworks);

  return (
    <section
      className={CARD_CLASS}
      aria-label={`Latency histogram for ${activeScenario?.title ?? 'scenario'}`}
    >
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
        <div className="min-w-0">
          <h3 className="m-0 text-sm font-semibold tracking-tight text-fd-foreground">
            Latency Histogram
          </h3>
          <p className="m-0 mt-0.5 text-xs text-fd-muted-foreground">
            Request distribution across latency buckets
          </p>
        </div>
        {frameworks.length > 1 && (
          <div
            className="inline-flex rounded-lg border border-fd-border bg-fd-background p-0.5 text-xs"
            role="group"
            aria-label="Histogram framework"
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

      <div className="h-[290px] w-full min-w-0">
        {mounted && rows.length > 0 ? (
          <ResponsiveContainer width="100%" height="100%">
            <BarChart data={rows} margin={{ top: 10, right: 12, left: 4, bottom: 28 }}>
              <CartesianGrid stroke="var(--bench-grid)" strokeDasharray="3 3" vertical={false} />
              <XAxis
                dataKey="label"
                stroke="var(--bench-axis)"
                tick={{ fontSize: 10, fill: 'var(--bench-axis)' }}
                angle={-32}
                textAnchor="end"
                minTickGap={8}
                height={52}
              />
              <YAxis
                tickFormatter={(v: number) => formatCount(v)}
                stroke="var(--bench-axis)"
                tick={{ fontSize: 11, fill: 'var(--bench-axis)' }}
                width={52}
              />
              <Tooltip
                cursor={{ fill: 'var(--bench-grid)' }}
                content={({ active, payload }) => {
                  if (!active || !payload || payload.length === 0) return null;
                  const row = payload[0]?.payload as BucketRow | undefined;
                  if (!row) return null;
                  return (
                    <div className={TOOLTIP_SURFACE_CLASS}>
                      <div className="font-mono font-semibold text-fd-foreground">
                        {row.rangeLabel}
                      </div>
                      <div className="mt-1 flex items-center justify-between gap-4">
                        <span className="text-fd-muted-foreground">Requests</span>
                        <span className="font-mono font-medium">
                          {row.count.toLocaleString()} ({formatPercent(row.share, 1)})
                        </span>
                      </div>
                    </div>
                  );
                }}
              />
              <Bar
                dataKey="count"
                name={activeScenario?.framework ?? 'requests'}
                fill={fill}
                fillOpacity={0.85}
                radius={[4, 4, 0, 0]}
                isAnimationActive={false}
              />
            </BarChart>
          </ResponsiveContainer>
        ) : (
          <div className="flex h-full items-center justify-center rounded-lg border border-dashed border-fd-border text-xs text-fd-muted-foreground">
            {rows.length === 0 ? 'No histogram buckets available' : 'Loading histogram…'}
          </div>
        )}
      </div>
    </section>
  );
}

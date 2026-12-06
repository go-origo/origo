import { useEffect, useMemo, useState } from 'react';
import {
  Bar,
  BarChart,
  CartesianGrid,
  Legend,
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
  formatLatencyMs,
  formatRpsShort,
  useMounted,
} from '../format';
import { workloadMeta } from '../publicData';

export interface PublicLatencyChartProps {
  scenarios: PublicScenario[];
  allFrameworks: string[];
}

interface LatencyRow {
  label: string;
  fullLabel: string;
  endpoint: string;
  p50: number;
  p90: number;
  p95: number;
  p99: number;
  min: number;
  mean: number;
  max: number;
}

export function PublicLatencyChart({
  scenarios,
  allFrameworks,
}: PublicLatencyChartProps) {
  const mounted = useMounted();

  const openScenarios = useMemo(
    () => scenarios.filter((s) => s.mode === 'open'),
    [scenarios],
  );
  const closedScenarios = useMemo(
    () => scenarios.filter((s) => s.mode === 'closed'),
    [scenarios],
  );

  const hasOpen = openScenarios.length > 0;
  const hasClosed = closedScenarios.length > 0;

  const [mode, setMode] = useState<'open' | 'closed'>(() =>
    hasOpen ? 'open' : 'closed',
  );

  useEffect(() => {
    if (mode === 'open' && !hasOpen && hasClosed) {
      setMode('closed');
    } else if (mode === 'closed' && !hasClosed && hasOpen) {
      setMode('open');
    }
  }, [mode, hasOpen, hasClosed]);

  const modePool = mode === 'open' ? openScenarios : closedScenarios;

  const [selectedFw, setSelectedFw] = useState<string>(
    () => allFrameworks[0] ?? PRIMARY_FRAMEWORK,
  );

  useEffect(() => {
    if (!allFrameworks.includes(selectedFw) && allFrameworks[0]) {
      setSelectedFw(allFrameworks[0]);
    }
  }, [allFrameworks, selectedFw]);

  const activeFw = allFrameworks.includes(selectedFw)
    ? selectedFw
    : (allFrameworks[0] ?? PRIMARY_FRAMEWORK);

  const rows: LatencyRow[] = useMemo(() => {
    const fwPool =
      allFrameworks.length > 1
        ? modePool.filter((s) => s.framework === activeFw)
        : modePool;

    const core =
      mode === 'closed'
        ? fwPool.filter((s) => workloadMeta(s).category !== 'payload')
        : fwPool;
    const finalPool = core.length > 0 ? core : fwPool;

    return finalPool.map((s) => {
      const meta = workloadMeta(s);
      return {
        label: meta.shortLabel,
        fullLabel: meta.label,
        endpoint: `${s.method} ${s.path}`,
        p50: s.latencyMs.p50,
        p90: s.latencyMs.p90,
        p95: s.latencyMs.p95,
        p99: s.latencyMs.p99,
        min: s.latencyMs.min,
        mean: s.latencyMs.mean,
        max: s.latencyMs.max,
      };
    });
  }, [modePool, mode, allFrameworks.length, activeFw]);

  if (rows.length === 0) return null;

  const openRate = openScenarios[0]?.rateQPS;
  const closedConcurrency = closedScenarios[0]?.concurrency;

  const subtitle =
    mode === 'open'
      ? `Steady arrival rate (${openRate ? `${formatRpsShort(openRate)} req/s` : 'fixed QPS'}) with coordinated-omission correction — reflects real production pacing`
      : `Saturated closed-loop core routes (${closedConcurrency ?? 64} concurrent workers pushing maximum throughput)`;

  return (
    <section className={CARD_CLASS} aria-label="Response latency percentiles">
      <div className="mb-4 flex flex-col gap-3 sm:flex-row sm:items-start sm:justify-between">
        <div className="min-w-0">
          <h3 className="m-0 text-sm font-semibold tracking-tight text-fd-foreground">
            Response Latency (p50 → p99)
          </h3>
          <p className="m-0 mt-0.5 text-xs text-fd-muted-foreground">{subtitle}</p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          {allFrameworks.length > 1 && (
            <div
              className="inline-flex rounded-lg border border-fd-border bg-fd-background p-0.5 text-xs"
              role="group"
              aria-label="Framework"
            >
              {allFrameworks.map((fw) => (
                <button
                  key={fw}
                  type="button"
                  onClick={() => setSelectedFw(fw)}
                  aria-pressed={activeFw === fw}
                  className={`cursor-pointer rounded-md px-2.5 py-1 font-medium transition-colors ${
                    activeFw === fw
                      ? 'bg-fd-secondary text-fd-secondary-foreground'
                      : 'text-fd-muted-foreground hover:text-fd-foreground'
                  }`}
                >
                  {fw}
                </button>
              ))}
            </div>
          )}

          {hasOpen && hasClosed && (
            <div
              className="inline-flex rounded-lg border border-fd-border bg-fd-background p-0.5 text-xs"
              role="group"
              aria-label="Load profile"
            >
              <button
                type="button"
                onClick={() => setMode('open')}
                aria-pressed={mode === 'open'}
                className={`cursor-pointer whitespace-nowrap rounded-md px-2.5 py-1 font-medium transition-colors ${
                  mode === 'open'
                    ? 'bg-fd-primary text-fd-primary-foreground'
                    : 'text-fd-muted-foreground hover:text-fd-foreground'
                }`}
              >
                Steady ({openRate ? `${formatRpsShort(openRate)}/s` : 'open'})
              </button>
              <button
                type="button"
                onClick={() => setMode('closed')}
                aria-pressed={mode === 'closed'}
                className={`cursor-pointer whitespace-nowrap rounded-md px-2.5 py-1 font-medium transition-colors ${
                  mode === 'closed'
                    ? 'bg-fd-primary text-fd-primary-foreground'
                    : 'text-fd-muted-foreground hover:text-fd-foreground'
                }`}
              >
                Saturated ({closedConcurrency ?? 64} conn)
              </button>
            </div>
          )}
        </div>
      </div>

      <div className="h-[280px] w-full min-w-0">
        {mounted ? (
          <ResponsiveContainer width="100%" height="100%">
            <BarChart data={rows} margin={{ top: 8, right: 12, left: 4, bottom: 4 }}>
              <CartesianGrid
                stroke="var(--bench-grid)"
                strokeDasharray="3 3"
                vertical={false}
              />
              <XAxis
                dataKey="label"
                stroke="var(--bench-axis)"
                tick={{ fontSize: 11, fill: 'var(--bench-axis)' }}
                interval={0}
              />
              <YAxis
                tickFormatter={(v: number) => formatLatencyMs(v)}
                stroke="var(--bench-axis)"
                tick={{ fontSize: 11, fill: 'var(--bench-axis)' }}
                width={62}
              />
              <Tooltip
                cursor={{ fill: 'var(--bench-grid)' }}
                content={({ active, payload }) => {
                  if (!active || !payload || payload.length === 0) return null;
                  const row = payload[0]?.payload as LatencyRow | undefined;
                  if (!row) return null;
                  const stats: { label: string; value: number; strong?: boolean }[] = [
                    { label: 'Min', value: row.min },
                    { label: 'Mean', value: row.mean },
                    { label: 'p50 (Median)', value: row.p50, strong: true },
                    { label: 'p90', value: row.p90 },
                    { label: 'p95', value: row.p95 },
                    { label: 'p99', value: row.p99, strong: true },
                    { label: 'Max', value: row.max },
                  ];
                  return (
                    <div className={TOOLTIP_SURFACE_CLASS}>
                      <div className="font-semibold text-fd-foreground">{row.fullLabel}</div>
                      <div className="mt-0.5 font-mono text-[10px] text-fd-muted-foreground">
                        {row.endpoint}
                      </div>
                      <div className="mt-2 space-y-0.5 border-t border-fd-border pt-1.5 font-mono text-[11px] tabular-nums">
                        {stats.map((st) => (
                          <div key={st.label} className="flex justify-between gap-6">
                            <span className="text-fd-muted-foreground">{st.label}</span>
                            <span
                              className={
                                st.strong ? 'font-semibold text-fd-foreground' : ''
                              }
                            >
                              {formatLatencyMs(st.value)}
                            </span>
                          </div>
                        ))}
                      </div>
                    </div>
                  );
                }}
              />
              <Legend wrapperStyle={{ fontSize: '12px', paddingTop: '6px' }} />
              <Bar
                dataKey="p50"
                name="p50 (Median)"
                fill="var(--bench-series-origo)"
                radius={[4, 4, 0, 0]}
                maxBarSize={24}
                isAnimationActive={false}
              />
              <Bar
                dataKey="p90"
                name="p90"
                fill="var(--bench-series-5)"
                radius={[4, 4, 0, 0]}
                maxBarSize={24}
                isAnimationActive={false}
              />
              <Bar
                dataKey="p95"
                name="p95"
                fill="var(--bench-series-2)"
                radius={[4, 4, 0, 0]}
                maxBarSize={24}
                isAnimationActive={false}
              />
              <Bar
                dataKey="p99"
                name="p99"
                fill="var(--bench-series-4)"
                radius={[4, 4, 0, 0]}
                maxBarSize={24}
                isAnimationActive={false}
              />
            </BarChart>
          </ResponsiveContainer>
        ) : (
          <div className="flex h-full items-center justify-center rounded-lg border border-dashed border-fd-border text-xs text-fd-muted-foreground">
            Loading latency chart…
          </div>
        )}
      </div>
    </section>
  );
}

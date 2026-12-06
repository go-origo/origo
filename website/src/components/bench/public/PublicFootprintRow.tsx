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
import type { FrameworkStartup, ScalingPoint, Startup } from '../types';
import {
  CARD_CLASS,
  PRIMARY_FRAMEWORK,
  TOOLTIP_SURFACE_CLASS,
  formatBytes,
  formatLatencyMs,
  formatNs,
  formatRps,
  formatRpsShort,
  frameworkColor,
  sortFrameworks,
  useMounted,
} from '../format';
import { workloadMeta } from '../publicData';

export interface PublicFootprintRowProps {
  scaling: ScalingPoint[];
  startup: Startup;
  frameworkStartups?: FrameworkStartup[];
  allFrameworks: string[];
}

interface ScalingRow {
  concurrency: number;
  [fw: string]: number;
}

export function PublicFootprintRow({
  scaling,
  startup,
  frameworkStartups,
  allFrameworks,
}: PublicFootprintRowProps) {
  const mounted = useMounted();
  const [scalingMetric, setScalingMetric] = useState<'rps' | 'p99'>('rps');

  const scenarioIds = useMemo(() => {
    const seen = new Set<string>();
    for (const p of scaling) seen.add(p.scenario);
    return [...seen];
  }, [scaling]);

  const [selectedScenario, setSelectedScenario] = useState<string>(
    () => scenarioIds[0] ?? '',
  );

  const activeScenario = scenarioIds.includes(selectedScenario)
    ? selectedScenario
    : (scenarioIds[0] ?? '');

  const { rows, frameworks, concurrencies } = useMemo(() => {
    const filtered = scaling.filter((p) => p.scenario === activeScenario);
    const fws = sortFrameworks([...new Set(filtered.map((p) => p.framework))]);
    const byConc = new Map<number, ScalingRow>();
    for (const p of filtered) {
      const row = byConc.get(p.concurrency) ?? { concurrency: p.concurrency };
      row[p.framework] = scalingMetric === 'rps' ? p.rps : p.p99Ms;
      byConc.set(p.concurrency, row);
    }
    const sorted = [...byConc.values()].sort(
      (a, b) => a.concurrency - b.concurrency,
    );
    return {
      rows: sorted,
      frameworks: fws,
      concurrencies: sorted.map((r) => r.concurrency),
    };
  }, [scaling, activeScenario, scalingMetric]);

  const showScaling = concurrencies.length >= 2;
  const maxBuildNs = Math.max(1, ...startup.build.map((b) => b.nsPerOp));
  const sortedStartups = useMemo(() => {
    if (!frameworkStartups || frameworkStartups.length <= 1) return [];
    const order = sortFrameworks(frameworkStartups.map((f) => f.framework));
    return [...frameworkStartups].sort(
      (a, b) => order.indexOf(a.framework) - order.indexOf(b.framework),
    );
  }, [frameworkStartups]);

  const startupTiles = [
    {
      label: 'Cold Start',
      value: formatLatencyMs(startup.coldStartMs.median),
      sub: 'exec → listening',
    },
    {
      label: 'Idle Memory',
      value: formatBytes(startup.idleRSSBytes),
      sub: `heap ${formatBytes(startup.idleHeapBytes)}`,
    },
    {
      label: 'Static Binary',
      value: formatBytes(startup.binaryBytes),
      sub: '0 external deps',
    },
  ];

  return (
    <div
      className={`grid grid-cols-1 gap-4 ${showScaling ? 'lg:grid-cols-2' : ''}`}
    >
      {showScaling && (
        <section
          className={CARD_CLASS}
          aria-label="Throughput and latency scaling under concurrency"
        >
          <div className="mb-3 flex flex-wrap items-start justify-between gap-2">
            <div className="min-w-0">
              <h3 className="m-0 text-sm font-semibold tracking-tight text-fd-foreground">
                Scaling Under Concurrency
              </h3>
              <p className="m-0 mt-0.5 text-xs text-fd-muted-foreground">
                {scalingMetric === 'rps'
                  ? 'Throughput as concurrent connections increase'
                  : 'p99 latency as concurrent connections increase'}
              </p>
            </div>

            <div className="flex flex-wrap items-center gap-1.5">
              {scenarioIds.length > 1 && (
                <div
                  className="inline-flex rounded-lg border border-fd-border bg-fd-background p-0.5 text-xs"
                  role="group"
                  aria-label="Scaling route"
                >
                  {scenarioIds.map((id) => (
                    <button
                      key={id}
                      type="button"
                      onClick={() => setSelectedScenario(id)}
                      aria-pressed={activeScenario === id}
                      className={`cursor-pointer rounded-md px-2 py-1 font-medium transition-colors ${
                        activeScenario === id
                          ? 'bg-fd-secondary text-fd-secondary-foreground'
                          : 'text-fd-muted-foreground hover:text-fd-foreground'
                      }`}
                    >
                      {workloadMeta({ id, title: id }).shortLabel}
                    </button>
                  ))}
                </div>
              )}

              <div
                className="inline-flex rounded-lg border border-fd-border bg-fd-background p-0.5 text-xs"
                role="group"
                aria-label="Scaling metric"
              >
                <button
                  type="button"
                  onClick={() => setScalingMetric('rps')}
                  aria-pressed={scalingMetric === 'rps'}
                  className={`cursor-pointer rounded-md px-2 py-1 font-medium transition-colors ${
                    scalingMetric === 'rps'
                      ? 'bg-fd-primary text-fd-primary-foreground'
                      : 'text-fd-muted-foreground hover:text-fd-foreground'
                  }`}
                >
                  Throughput
                </button>
                <button
                  type="button"
                  onClick={() => setScalingMetric('p99')}
                  aria-pressed={scalingMetric === 'p99'}
                  className={`cursor-pointer rounded-md px-2 py-1 font-medium transition-colors ${
                    scalingMetric === 'p99'
                      ? 'bg-fd-primary text-fd-primary-foreground'
                      : 'text-fd-muted-foreground hover:text-fd-foreground'
                  }`}
                >
                  p99 Latency
                </button>
              </div>
            </div>
          </div>

          <div className="h-[235px] w-full min-w-0">
            {mounted ? (
              <ResponsiveContainer width="100%" height="100%">
                <LineChart
                  data={rows}
                  margin={{ top: 10, right: 16, left: 4, bottom: 4 }}
                >
                  <CartesianGrid stroke="var(--bench-grid)" strokeDasharray="3 3" />
                  <XAxis
                    dataKey="concurrency"
                    type="number"
                    scale="log"
                    domain={['dataMin', 'dataMax']}
                    ticks={concurrencies}
                    tickFormatter={(v: number) => `${v} conn`}
                    stroke="var(--bench-axis)"
                    tick={{ fontSize: 11, fill: 'var(--bench-axis)' }}
                  />
                  <YAxis
                    tickFormatter={(v: number) =>
                      scalingMetric === 'rps'
                        ? formatRpsShort(v)
                        : formatLatencyMs(v)
                    }
                    stroke="var(--bench-axis)"
                    tick={{ fontSize: 11, fill: 'var(--bench-axis)' }}
                    width={58}
                  />
                  <Tooltip
                    content={({ active, payload }) => {
                      if (!active || !payload || payload.length === 0) return null;
                      const row = payload[0]?.payload as ScalingRow | undefined;
                      if (!row) return null;
                      return (
                        <div className={TOOLTIP_SURFACE_CLASS}>
                          <div className="mb-1 font-mono font-semibold text-fd-foreground">
                            {row.concurrency} concurrent connections
                          </div>
                          <div className="space-y-1 font-mono text-[11px] tabular-nums">
                            {frameworks.map((fw) => {
                              const v = row[fw];
                              if (v === undefined) return null;
                              return (
                                <div
                                  key={fw}
                                  className="flex items-center justify-between gap-4"
                                >
                                  <span className="inline-flex items-center gap-1.5">
                                    <span
                                      className="inline-block size-2 rounded-full"
                                      style={{
                                        background: frameworkColor(fw, allFrameworks),
                                      }}
                                    />
                                    <span>{fw}</span>
                                  </span>
                                  <span className="font-medium">
                                    {scalingMetric === 'rps'
                                      ? formatRps(v)
                                      : `p99 ${formatLatencyMs(v)}`}
                                  </span>
                                </div>
                              );
                            })}
                          </div>
                        </div>
                      );
                    }}
                  />
                  {frameworks.length > 1 && (
                    <Legend wrapperStyle={{ fontSize: '11px', paddingTop: '6px' }} />
                  )}
                  {frameworks.map((fw) => (
                    <Line
                      key={fw}
                      type="monotone"
                      dataKey={fw}
                      name={fw}
                      stroke={frameworkColor(fw, allFrameworks)}
                      strokeWidth={fw === PRIMARY_FRAMEWORK ? 2.4 : 2}
                      dot={{ r: 3.5 }}
                      activeDot={{ r: 5 }}
                      isAnimationActive={false}
                    />
                  ))}
                </LineChart>
              </ResponsiveContainer>
            ) : (
              <div className="flex h-full items-center justify-center rounded-lg border border-dashed border-fd-border text-xs text-fd-muted-foreground">
                Loading scaling chart…
              </div>
            )}
          </div>
        </section>
      )}

      <section
        className={CARD_CLASS}
        aria-label="Startup speed, memory footprint, and one-time Build cost"
      >
        <div className="mb-3">
          <h3 className="m-0 text-sm font-semibold tracking-tight text-fd-foreground">
            Startup &amp; One-Time <code className="text-[13px]">Build()</code>
          </h3>
          <p className="m-0 mt-0.5 text-xs text-fd-muted-foreground">
            Reflection, validation rules, and OpenAPI schemas compile once at startup — zero reflection per request.
          </p>
        </div>

        <div className="grid grid-cols-3 gap-2.5">
          {startupTiles.map((tile) => (
            <div
              key={tile.label}
              className="rounded-lg border border-fd-border bg-fd-background/70 p-2.5 sm:p-3"
            >
              <div className="text-[10px] font-medium uppercase tracking-wider text-fd-muted-foreground">
                {tile.label}
              </div>
              <div className="mt-1 font-mono text-base font-semibold tracking-tight text-fd-foreground sm:text-lg tabular-nums">
                {tile.value}
              </div>
              <div className="mt-0.5 text-[11px] text-fd-muted-foreground">
                {tile.sub}
              </div>
            </div>
          ))}
        </div>

        {sortedStartups.length > 1 && (
          <div className="mt-4 border-t border-fd-border pt-3">
            <div className="mb-2 text-[11px] font-medium uppercase tracking-wider text-fd-muted-foreground">
              Binary &amp; Startup Comparison
            </div>
            <div className="overflow-x-auto rounded-lg border border-fd-border">
              <table className="bench-table w-full border-collapse text-left">
                <thead>
                  <tr className="border-b border-fd-border bg-fd-muted/50 text-[10px] uppercase tracking-wider text-fd-muted-foreground">
                    <th className="font-medium">Framework</th>
                    <th className="text-right font-medium">Cold Start</th>
                    <th className="text-right font-medium">Idle RAM</th>
                    <th className="text-right font-medium">Binary</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-fd-border">
                  {sortedStartups.map((fs) => {
                    const isPrimary = fs.framework === PRIMARY_FRAMEWORK;
                    return (
                      <tr
                        key={fs.framework}
                        className={isPrimary ? 'bg-fd-accent/35' : ''}
                      >
                        <td className="whitespace-nowrap font-mono text-xs text-fd-foreground">
                          <span className="inline-flex items-center gap-1.5">
                            <span
                              className="inline-block size-2 rounded-full"
                              style={{
                                background: frameworkColor(
                                  fs.framework,
                                  allFrameworks,
                                ),
                              }}
                            />
                            <span className={isPrimary ? 'font-semibold' : ''}>
                              {fs.framework}
                            </span>
                          </span>
                        </td>
                        <td className="whitespace-nowrap text-right font-mono text-xs text-fd-foreground tabular-nums">
                          {formatLatencyMs(fs.coldStartMs.median)}
                        </td>
                        <td className="whitespace-nowrap text-right font-mono text-xs text-fd-foreground tabular-nums">
                          {formatBytes(fs.idleRSSBytes)}
                        </td>
                        <td className="whitespace-nowrap text-right font-mono text-xs text-fd-muted-foreground tabular-nums">
                          {formatBytes(fs.binaryBytes)}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          </div>
        )}

        {startup.build.length > 0 && (
          <div className="mt-4 space-y-2.5 border-t border-fd-border pt-3">
            <div className="flex items-center justify-between text-[11px] text-fd-muted-foreground">
              <span>
                One-time <code className="text-[11px]">Build()</code> compile cost
              </span>
              <span className="font-mono">time · memory</span>
            </div>

            {startup.build.map((b) => {
              const widthPct = Math.max(
                4,
                Math.round((b.nsPerOp / maxBuildNs) * 100),
              );
              return (
                <div key={b.commands} className="space-y-1">
                  <div className="flex items-center justify-between text-xs">
                    <span className="font-medium text-fd-foreground">
                      {b.commands.toLocaleString()} commands
                    </span>
                    <span className="font-mono text-[11px] text-fd-muted-foreground tabular-nums">
                      <span className="font-semibold text-fd-foreground">
                        {formatNs(b.nsPerOp)}
                      </span>{' '}
                      · {formatBytes(b.bytesPerOp)}
                    </span>
                  </div>
                  <div className="h-2 w-full overflow-hidden rounded-full bg-fd-muted/60">
                    <div
                      className="h-full rounded-full"
                      style={{
                        width: `${widthPct}%`,
                        background: 'var(--bench-series-origo)',
                      }}
                    />
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </section>
    </div>
  );
}

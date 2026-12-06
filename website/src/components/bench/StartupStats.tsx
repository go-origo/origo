import { useMemo } from 'react';
import {
  Bar,
  BarChart,
  CartesianGrid,
  LabelList,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
} from 'recharts';
import type { FrameworkStartup, Startup } from './types';
import {
  CARD_CLASS,
  PRIMARY_FRAMEWORK,
  TOOLTIP_SURFACE_CLASS,
  formatBytes,
  formatLatencyMs,
  formatNs,
  formatSpread,
  frameworkColor,
  sortFrameworks,
  useMounted,
} from './format';

export interface StartupStatsProps {
  startup: Startup;
  frameworkStartups?: FrameworkStartup[];
  allFrameworks?: string[];
}

export function StartupStats({
  startup,
  frameworkStartups,
  allFrameworks,
}: StartupStatsProps) {
  const mounted = useMounted();
  const coldSpread = formatSpread(startup.coldStartMs);

  const sortedStartups = useMemo(() => {
    if (!frameworkStartups || frameworkStartups.length <= 1) return [];
    const order = sortFrameworks(frameworkStartups.map((f) => f.framework));
    return [...frameworkStartups].sort(
      (a, b) => order.indexOf(a.framework) - order.indexOf(b.framework),
    );
  }, [frameworkStartups]);

  const buildRows = startup.build.map((b) => ({
    label: `${b.commands} cmds`,
    commands: b.commands,
    ms: Number((b.nsPerOp / 1_000_000).toFixed(3)),
    nsPerOp: b.nsPerOp,
    bytesPerOp: b.bytesPerOp,
    allocsPerOp: b.allocsPerOp,
  }));

  const stats = [
    {
      label: 'Cold Start',
      value: formatLatencyMs(startup.coldStartMs.median),
      sub: `± ${formatLatencyMs(coldSpread)} (exec → ready)`,
    },
    {
      label: 'Binary Size',
      value: formatBytes(startup.binaryBytes),
      sub: 'Stripped static Go binary',
    },
    {
      label: 'Idle RSS',
      value: formatBytes(startup.idleRSSBytes),
      sub: 'After Build(), before traffic',
    },
    {
      label: 'Idle Heap',
      value: formatBytes(startup.idleHeapBytes),
      sub: 'Live Go heap at rest',
    },
  ];

  return (
    <section
      className={CARD_CLASS}
      aria-label="Startup footprint and Build cost versus command count"
    >
      <div className="mb-3">
        <h3 className="m-0 text-sm font-semibold tracking-tight text-fd-foreground">
          Startup Footprint &amp; Build() Cost
        </h3>
        <p className="m-0 mt-0.5 text-xs text-fd-muted-foreground">
          All reflection, plan compilation, validation rules, and OpenAPI bytes are paid once during{' '}
          <code className="text-[11px]">Build()</code>
        </p>
      </div>

      <div className="grid grid-cols-1 gap-4 lg:grid-cols-12">
        <div className="grid grid-cols-2 gap-3 lg:col-span-5">
          {stats.map((st) => (
            <div
              key={st.label}
              className="rounded-lg border border-fd-border bg-fd-background/70 p-3"
            >
              <div className="text-[11px] font-medium uppercase tracking-wider text-fd-muted-foreground">
                {st.label}
              </div>
              <div className="mt-1 font-mono text-lg font-semibold text-fd-foreground">
                {st.value}
              </div>
              <div className="mt-0.5 text-[11px] text-fd-muted-foreground">{st.sub}</div>
            </div>
          ))}
        </div>

        <div className="min-w-0 lg:col-span-7">
          <div className="mb-1.5 flex items-center justify-between text-xs text-fd-muted-foreground">
            <span>
              <code className="text-[11px]">Build()</code> latency vs registered commands
            </span>
            <span className="font-mono text-[11px]">log scale · O(n) build</span>
          </div>
          <div className="h-[200px] w-full min-w-0">
            {mounted && buildRows.length > 0 ? (
              <ResponsiveContainer width="100%" height="100%">
                <BarChart data={buildRows} margin={{ top: 20, right: 16, left: 4, bottom: 4 }}>
                  <CartesianGrid stroke="var(--bench-grid)" strokeDasharray="3 3" vertical={false} />
                  <XAxis
                    dataKey="label"
                    stroke="var(--bench-axis)"
                    tick={{ fontSize: 11, fill: 'var(--bench-axis)' }}
                  />
                  <YAxis
                    scale="log"
                    domain={[0.05, 'auto']}
                    allowDataOverflow
                    tickFormatter={(v: number) => formatLatencyMs(v)}
                    stroke="var(--bench-axis)"
                    tick={{ fontSize: 11, fill: 'var(--bench-axis)' }}
                    width={62}
                  />
                  <Tooltip
                    cursor={{ fill: 'var(--bench-grid)' }}
                    content={({ active, payload }) => {
                      if (!active || !payload || payload.length === 0) return null;
                      const row = payload[0]?.payload as (typeof buildRows)[number] | undefined;
                      if (!row) return null;
                      return (
                        <div className={TOOLTIP_SURFACE_CLASS}>
                          <div className="font-mono font-semibold text-fd-foreground">
                            Build({row.commands} commands)
                          </div>
                          <div className="mt-1 space-y-0.5 font-mono text-[11px]">
                            <div className="flex justify-between gap-4">
                              <span className="text-fd-muted-foreground">Time</span>
                              <span>{formatNs(row.nsPerOp)}</span>
                            </div>
                            <div className="flex justify-between gap-4">
                              <span className="text-fd-muted-foreground">Memory</span>
                              <span>{formatBytes(row.bytesPerOp)}</span>
                            </div>
                            <div className="flex justify-between gap-4">
                              <span className="text-fd-muted-foreground">Allocs</span>
                              <span>{row.allocsPerOp.toLocaleString()}</span>
                            </div>
                          </div>
                        </div>
                      );
                    }}
                  />
                  <Bar
                    dataKey="ms"
                    name="Build() time"
                    fill="var(--bench-series-origo)"
                    fillOpacity={0.85}
                    radius={[4, 4, 0, 0]}
                    maxBarSize={56}
                    isAnimationActive={false}
                  >
                    <LabelList
                      dataKey="nsPerOp"
                      position="top"
                      formatter={(v: unknown) => formatNs(Number(v))}
                      style={{ fontSize: 10, fill: 'var(--bench-axis)', fontFamily: 'monospace' }}
                    />
                  </Bar>
                </BarChart>
              </ResponsiveContainer>
            ) : (
              <div className="flex h-full items-center justify-center rounded-lg border border-dashed border-fd-border text-xs text-fd-muted-foreground">
                Loading build scaling chart…
              </div>
            )}
          </div>
        </div>
      </div>

      {sortedStartups.length > 1 && (
        <div className="mt-4 border-t border-fd-border pt-4">
          <div className="mb-2 text-xs font-semibold text-fd-foreground">
            Framework Startup &amp; Binary Footprint Comparison
          </div>
          <div className="overflow-x-auto rounded-lg border border-fd-border">
            <table className="bench-table w-full border-collapse text-left">
              <thead>
                <tr className="border-b border-fd-border bg-fd-muted/60 text-[11px] uppercase tracking-wider text-fd-muted-foreground">
                  <th className="font-medium">Framework</th>
                  <th className="text-right font-medium">Cold Start</th>
                  <th className="text-right font-medium">Idle RSS</th>
                  <th className="text-right font-medium">Idle Heap</th>
                  <th className="text-right font-medium">Binary Size</th>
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
                      <td className="whitespace-nowrap font-mono text-fd-foreground">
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
                      <td className="whitespace-nowrap text-right font-mono text-fd-foreground tabular-nums">
                        {formatLatencyMs(fs.coldStartMs.median)}
                      </td>
                      <td className="whitespace-nowrap text-right font-mono text-fd-foreground tabular-nums">
                        {formatBytes(fs.idleRSSBytes)}
                      </td>
                      <td className="whitespace-nowrap text-right font-mono text-fd-muted-foreground tabular-nums">
                        {formatBytes(fs.idleHeapBytes)}
                      </td>
                      <td className="whitespace-nowrap text-right font-mono text-fd-muted-foreground tabular-nums">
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
    </section>
  );
}

import { useMemo, useState } from 'react';
import {
  Bar,
  BarChart,
  CartesianGrid,
  ErrorBar,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
} from 'recharts';
import type { MicroBench } from './types';
import {
  CARD_CLASS,
  TOOLTIP_SURFACE_CLASS,
  formatBytes,
  formatNs,
  shortPkg,
  useMounted,
} from './format';

export interface MicroBenchChartProps {
  benches: MicroBench[];
}

interface MicroRow {
  label: string;
  pkgShort: string;
  name: string;
  median: number;
  min: number;
  max: number;
  errorRange: [number, number];
  bytesPerOp: number;
  allocsPerOp: number;
  samples: number;
}

export function MicroBenchChart({ benches }: MicroBenchChartProps) {
  const mounted = useMounted();
  const [selectedPkg, setSelectedPkg] = useState<string>('all');
  const [logX, setLogX] = useState<boolean>(true);

  const packages = useMemo(() => {
    const seen = new Set<string>();
    for (const b of benches) seen.add(shortPkg(b.pkg));
    return ['all', ...seen];
  }, [benches]);

  const rows: MicroRow[] = useMemo(() => {
    return benches
      .filter((b) => selectedPkg === 'all' || shortPkg(b.pkg) === selectedPkg)
      .map((b) => {
        const pkgShort = shortPkg(b.pkg);
        const median = Math.max(1, b.nsPerOp.median);
        const min = Math.max(0.5, b.nsPerOp.min);
        const max = Math.max(median, b.nsPerOp.max);
        return {
          label: selectedPkg === 'all' ? `${pkgShort}/${b.name}` : b.name,
          pkgShort,
          name: b.name,
          median,
          min,
          max,
          errorRange: [Math.max(0, median - min), Math.max(0, max - median)],
          bytesPerOp: b.bytesPerOp,
          allocsPerOp: b.allocsPerOp,
          samples: b.samples,
        };
      });
  }, [benches, selectedPkg]);

  const chartHeight = Math.max(240, rows.length * 30 + 44);

  const logTicks = useMemo(() => {
    if (!logX || rows.length === 0) return undefined;
    const maxVal = Math.max(...rows.map((r) => r.max));
    const candidates = [10, 100, 1_000, 10_000, 100_000, 1_000_000];
    return candidates.filter((t) => t <= maxVal * 2.5);
  }, [logX, rows]);

  return (
    <section
      className={CARD_CLASS}
      aria-label="Go microbenchmark latency and allocations per operation"
    >
      <div className="mb-3 flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          <h3 className="m-0 text-sm font-semibold tracking-tight text-fd-foreground">
            Go Microbenchmarks (ns/op)
          </h3>
          <p className="m-0 mt-0.5 text-xs text-fd-muted-foreground">
            Median ns/op with min–max error bars across repeated <code className="text-[11px]">go test -bench</code> samples
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <div className="flex flex-wrap gap-1" role="group" aria-label="Filter by package">
            {packages.map((pkg) => (
              <button
                key={pkg}
                type="button"
                onClick={() => setSelectedPkg(pkg)}
                aria-pressed={selectedPkg === pkg}
                className={`cursor-pointer rounded-md border px-2 py-1 font-mono text-[11px] font-medium transition-colors ${
                  selectedPkg === pkg
                    ? 'border-fd-primary bg-fd-primary text-fd-primary-foreground'
                    : 'border-fd-border bg-fd-background text-fd-muted-foreground hover:text-fd-foreground'
                }`}
              >
                {pkg}
              </button>
            ))}
          </div>

          <div
            className="inline-flex rounded-lg border border-fd-border bg-fd-background p-0.5 text-xs"
            role="group"
            aria-label="X-axis scale"
          >
            <button
              type="button"
              onClick={() => setLogX(false)}
              aria-pressed={!logX}
              className={`cursor-pointer rounded-md px-2 py-0.5 text-[11px] font-medium transition-colors ${
                !logX
                  ? 'bg-fd-primary text-fd-primary-foreground'
                  : 'text-fd-muted-foreground hover:text-fd-foreground'
              }`}
            >
              Linear
            </button>
            <button
              type="button"
              onClick={() => setLogX(true)}
              aria-pressed={logX}
              className={`cursor-pointer rounded-md px-2 py-0.5 text-[11px] font-medium transition-colors ${
                logX
                  ? 'bg-fd-primary text-fd-primary-foreground'
                  : 'text-fd-muted-foreground hover:text-fd-foreground'
              }`}
            >
              Log X
            </button>
          </div>
        </div>
      </div>

      <div className="w-full min-w-0" style={{ height: chartHeight }}>
        {mounted && rows.length > 0 ? (
          <ResponsiveContainer width="100%" height="100%">
            <BarChart
              data={rows}
              layout="vertical"
              margin={{ top: 6, right: 20, left: 6, bottom: 8 }}
            >
              <CartesianGrid stroke="var(--bench-grid)" strokeDasharray="3 3" horizontal={false} />
              <XAxis
                type="number"
                scale={logX ? 'log' : 'linear'}
                domain={logX ? [10, 'auto'] : [0, 'auto']}
                ticks={logTicks}
                allowDataOverflow={logX}
                tickFormatter={(v: number) => formatNs(v)}
                stroke="var(--bench-axis)"
                tick={{ fontSize: 10, fill: 'var(--bench-axis)' }}
                minTickGap={16}
              />
              <YAxis
                type="category"
                dataKey="label"
                width={132}
                stroke="var(--bench-axis)"
                tick={{ fontSize: 10, fill: 'var(--bench-axis)' }}
              />
              <Tooltip
                cursor={{ fill: 'var(--bench-grid)' }}
                content={({ active, payload }) => {
                  if (!active || !payload || payload.length === 0) return null;
                  const row = payload[0]?.payload as MicroRow | undefined;
                  if (!row) return null;
                  return (
                    <div className={TOOLTIP_SURFACE_CLASS}>
                      <div className="font-mono font-semibold text-fd-foreground">
                        {row.pkgShort}/{row.name}
                      </div>
                      <div className="mt-1 space-y-0.5 font-mono text-[11px]">
                        <div className="flex justify-between gap-4">
                          <span className="text-fd-muted-foreground">Median</span>
                          <span>{formatNs(row.median)}/op</span>
                        </div>
                        <div className="flex justify-between gap-4">
                          <span className="text-fd-muted-foreground">Min – Max</span>
                          <span>
                            {formatNs(row.min)} – {formatNs(row.max)}
                          </span>
                        </div>
                        <div className="flex justify-between gap-4">
                          <span className="text-fd-muted-foreground">Allocated</span>
                          <span>
                            {formatBytes(row.bytesPerOp)}/op · {row.allocsPerOp} allocs/op
                          </span>
                        </div>
                      </div>
                    </div>
                  );
                }}
              />
              <Bar
                dataKey="median"
                name="Median ns/op"
                fill="var(--bench-series-origo)"
                fillOpacity={0.85}
                radius={[0, 4, 4, 0]}
                barSize={16}
                isAnimationActive={false}
              >
                <ErrorBar
                  dataKey="errorRange"
                  direction="x"
                  width={4}
                  strokeWidth={1.5}
                  stroke="var(--color-fd-foreground)"
                />
              </Bar>
            </BarChart>
          </ResponsiveContainer>
        ) : (
          <div className="flex h-full items-center justify-center rounded-lg border border-dashed border-fd-border text-xs text-fd-muted-foreground">
            {rows.length === 0 ? 'No microbenchmarks match filter' : 'Loading microbenchmark chart…'}
          </div>
        )}
      </div>

      <div className="mt-4 overflow-x-auto rounded-lg border border-fd-border">
        <table className="bench-table w-full border-collapse text-left">
          <thead>
            <tr className="border-b border-fd-border bg-fd-muted/60 text-[11px] uppercase tracking-wider text-fd-muted-foreground">
              <th className="whitespace-nowrap font-medium">Benchmark</th>
              <th className="whitespace-nowrap text-right font-medium">Median / op</th>
              <th className="whitespace-nowrap text-right font-medium">Min – Max</th>
              <th className="whitespace-nowrap text-right font-medium">B / op</th>
              <th className="whitespace-nowrap text-right font-medium">Allocs / op</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-fd-border font-mono">
            {rows.map((r) => (
              <tr key={`${r.pkgShort}/${r.name}`} className="hover:bg-fd-accent/30">
                <td className="whitespace-nowrap font-medium text-fd-foreground">
                  <span className="text-fd-muted-foreground">{r.pkgShort}/</span>
                  {r.name}
                </td>
                <td className="whitespace-nowrap text-right text-fd-foreground">
                  {formatNs(r.median)}
                </td>
                <td className="whitespace-nowrap text-right text-fd-muted-foreground">
                  {formatNs(r.min)} – {formatNs(r.max)}
                </td>
                <td className="whitespace-nowrap text-right text-fd-foreground">
                  {formatBytes(r.bytesPerOp)}
                </td>
                <td className="whitespace-nowrap text-right text-fd-foreground">
                  {r.allocsPerOp}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </section>
  );
}

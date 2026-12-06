import { useMemo, useState } from 'react';
import type { Scenario } from './types';
import {
  CARD_CLASS,
  formatAllocs,
  formatBytes,
  formatLatencyMs,
  formatPercent,
  formatRpsShort,
  formatUs,
  frameworkColor,
  scenarioKey,
} from './format';

export interface ScenarioTableProps {
  scenarios: Scenario[];
  selectedKey?: string;
  onSelectScenario?: (key: string) => void;
  allFrameworks?: string[];
}

type SortField =
  | 'scenario'
  | 'framework'
  | 'mode'
  | 'rps'
  | 'min'
  | 'mean'
  | 'p50'
  | 'p90'
  | 'p95'
  | 'p99'
  | 'p999'
  | 'max'
  | 'cpuUs'
  | 'bytesPerReq'
  | 'allocsPerReq'
  | 'rssMax'
  | 'gcPauses'
  | 'errorRate';

const COLUMNS: { key: SortField; label: string; numeric?: boolean }[] = [
  { key: 'scenario', label: 'Scenario' },
  { key: 'framework', label: 'Framework' },
  { key: 'mode', label: 'Mode' },
  { key: 'rps', label: 'Req/s', numeric: true },
  { key: 'min', label: 'Min', numeric: true },
  { key: 'mean', label: 'Mean', numeric: true },
  { key: 'p50', label: 'p50', numeric: true },
  { key: 'p90', label: 'p90', numeric: true },
  { key: 'p95', label: 'p95', numeric: true },
  { key: 'p99', label: 'p99', numeric: true },
  { key: 'p999', label: 'p99.9', numeric: true },
  { key: 'max', label: 'Max', numeric: true },
  { key: 'cpuUs', label: 'CPU / req', numeric: true },
  { key: 'bytesPerReq', label: 'B / req', numeric: true },
  { key: 'allocsPerReq', label: 'Allocs / req', numeric: true },
  { key: 'rssMax', label: 'RSS max', numeric: true },
  { key: 'gcPauses', label: 'GC p99 / cyc', numeric: true },
  { key: 'errorRate', label: 'Errors', numeric: true },
];

function sortValue(s: Scenario, field: SortField): string | number {
  switch (field) {
    case 'scenario':
      return s.title;
    case 'framework':
      return s.framework;
    case 'mode':
      return s.mode;
    case 'rps':
      return s.throughput.rps.median;
    case 'min':
      return s.latencyMs.min;
    case 'mean':
      return s.latencyMs.mean;
    case 'p50':
      return s.latencyMs.p50;
    case 'p90':
      return s.latencyMs.p90;
    case 'p95':
      return s.latencyMs.p95;
    case 'p99':
      return s.latencyMs.p99;
    case 'p999':
      return s.latencyMs.p999;
    case 'max':
      return s.latencyMs.max;
    case 'cpuUs':
      return s.cpu.usPerReq;
    case 'bytesPerReq':
      return s.memory.bytesPerReq;
    case 'allocsPerReq':
      return s.memory.allocsPerReq;
    case 'rssMax':
      return s.memory.rssBytes.max;
    case 'gcPauses':
      return s.gc.pauseP99Us;
    case 'errorRate':
      return s.throughput.errorRate;
  }
}

export function ScenarioTable({
  scenarios,
  selectedKey,
  onSelectScenario,
  allFrameworks,
}: ScenarioTableProps) {
  const [sortField, setSortField] = useState<SortField>('rps');
  const [sortAsc, setSortAsc] = useState<boolean>(false);
  const [modeFilter, setModeFilter] = useState<'all' | 'closed' | 'open'>('all');

  const handleSort = (field: SortField) => {
    if (sortField === field) {
      setSortAsc((a) => !a);
    } else {
      setSortField(field);
      setSortAsc(field === 'scenario' || field === 'framework' || field === 'mode');
    }
  };

  const rows = useMemo(() => {
    const filtered = scenarios.filter(
      (s) => modeFilter === 'all' || s.mode === modeFilter,
    );
    return [...filtered].sort((a, b) => {
      const av = sortValue(a, sortField);
      const bv = sortValue(b, sortField);
      const cmp =
        typeof av === 'string' && typeof bv === 'string'
          ? av.localeCompare(bv)
          : Number(av) - Number(bv);
      return sortAsc ? cmp : -cmp;
    });
  }, [scenarios, modeFilter, sortField, sortAsc]);

  return (
    <section className={CARD_CLASS} aria-label="Full scenario benchmark results table">
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
        <div className="min-w-0">
          <h3 className="m-0 text-sm font-semibold tracking-tight text-fd-foreground">
            All Scenarios
          </h3>
          <p className="m-0 mt-0.5 text-xs text-fd-muted-foreground">
            Click column headers to sort; click a row to inspect it in the charts above
          </p>
        </div>

        <div
          className="inline-flex rounded-lg border border-fd-border bg-fd-background p-0.5 text-xs"
          role="group"
          aria-label="Filter by load mode"
        >
          {(['all', 'closed', 'open'] as const).map((m) => (
            <button
              key={m}
              type="button"
              onClick={() => setModeFilter(m)}
              aria-pressed={modeFilter === m}
              className={`cursor-pointer rounded-md px-2.5 py-1 capitalize font-medium transition-colors ${
                modeFilter === m
                  ? 'bg-fd-primary text-fd-primary-foreground'
                  : 'text-fd-muted-foreground hover:text-fd-foreground'
              }`}
            >
              {m}
            </button>
          ))}
        </div>
      </div>

      <div className="overflow-x-auto rounded-lg border border-fd-border">
        <table className="bench-table w-full min-w-[980px] border-collapse text-left">
          <thead>
            <tr className="border-b border-fd-border bg-fd-muted/60 text-[11px] uppercase tracking-wider text-fd-muted-foreground">
              {COLUMNS.map((col) => {
                const active = sortField === col.key;
                return (
                  <th
                    key={col.key}
                    scope="col"
                    aria-sort={
                      active ? (sortAsc ? 'ascending' : 'descending') : 'none'
                    }
                    className={`whitespace-nowrap font-medium ${
                      col.numeric ? 'text-right' : 'text-left'
                    }`}
                  >
                    <button
                      type="button"
                      onClick={() => handleSort(col.key)}
                      className={`inline-flex cursor-pointer items-center gap-1 transition-colors hover:text-fd-foreground ${
                        active ? 'text-fd-foreground font-semibold' : ''
                      }`}
                    >
                      <span>{col.label}</span>
                      <span aria-hidden="true" className="text-[10px]">
                        {active ? (sortAsc ? '▲' : '▼') : '↕'}
                      </span>
                    </button>
                  </th>
                );
              })}
            </tr>
          </thead>
          <tbody className="divide-y divide-fd-border">
            {rows.map((s) => {
              const key = scenarioKey(s);
              const isSelected = selectedKey === key;
              return (
                <tr
                  key={`${key}::${s.framework}`}
                  onClick={() => onSelectScenario?.(key)}
                  className={`transition-colors ${
                    onSelectScenario ? 'cursor-pointer' : ''
                  } ${
                    isSelected
                      ? 'bg-fd-accent/50'
                      : 'hover:bg-fd-accent/25'
                  }`}
                >
                  <td className="whitespace-nowrap font-medium text-fd-foreground">
                    <div>{s.title}</div>
                    <div className="font-mono text-[10px] text-fd-muted-foreground">
                      {s.method} {s.path}
                    </div>
                  </td>
                  <td className="whitespace-nowrap font-mono text-fd-foreground">
                    <span className="inline-flex items-center gap-1.5">
                      <span
                        className="inline-block size-2 rounded-full"
                        style={{ background: frameworkColor(s.framework, allFrameworks) }}
                      />
                      {s.framework}
                    </span>
                  </td>
                  <td className="whitespace-nowrap font-mono text-[11px]">
                    <span className="rounded border border-fd-border bg-fd-background px-1.5 py-0.5 text-fd-muted-foreground">
                      {s.mode === 'open' && s.rateQPS
                        ? `open ${formatRpsShort(s.rateQPS)}`
                        : s.mode}
                    </span>
                  </td>
                  <td className="whitespace-nowrap text-right font-mono font-semibold text-fd-foreground">
                    {formatRpsShort(s.throughput.rps.median)}
                  </td>
                  <td className="whitespace-nowrap text-right font-mono text-fd-muted-foreground">
                    {formatLatencyMs(s.latencyMs.min)}
                  </td>
                  <td className="whitespace-nowrap text-right font-mono text-fd-muted-foreground">
                    {formatLatencyMs(s.latencyMs.mean)}
                  </td>
                  <td className="whitespace-nowrap text-right font-mono text-fd-foreground">
                    {formatLatencyMs(s.latencyMs.p50)}
                  </td>
                  <td className="whitespace-nowrap text-right font-mono text-fd-muted-foreground">
                    {formatLatencyMs(s.latencyMs.p90)}
                  </td>
                  <td className="whitespace-nowrap text-right font-mono text-fd-muted-foreground">
                    {formatLatencyMs(s.latencyMs.p95)}
                  </td>
                  <td className="whitespace-nowrap text-right font-mono font-semibold text-fd-foreground">
                    {formatLatencyMs(s.latencyMs.p99)}
                  </td>
                  <td className="whitespace-nowrap text-right font-mono text-fd-muted-foreground">
                    {formatLatencyMs(s.latencyMs.p999)}
                  </td>
                  <td className="whitespace-nowrap text-right font-mono text-fd-muted-foreground">
                    {formatLatencyMs(s.latencyMs.max)}
                  </td>
                  <td className="whitespace-nowrap text-right font-mono text-fd-foreground">
                    {formatUs(s.cpu.usPerReq)}
                  </td>
                  <td className="whitespace-nowrap text-right font-mono text-fd-foreground">
                    {formatBytes(s.memory.bytesPerReq)}
                  </td>
                  <td className="whitespace-nowrap text-right font-mono text-fd-foreground">
                    {formatAllocs(s.memory.allocsPerReq)}
                  </td>
                  <td className="whitespace-nowrap text-right font-mono text-fd-muted-foreground">
                    {formatBytes(s.memory.rssBytes.max)}
                  </td>
                  <td className="whitespace-nowrap text-right font-mono text-fd-muted-foreground">
                    {formatUs(s.gc.pauseP99Us)} ({s.gc.cycles})
                  </td>
                  <td className="whitespace-nowrap text-right font-mono text-fd-muted-foreground">
                    {formatPercent(s.throughput.errorRate, 2)}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
    </section>
  );
}

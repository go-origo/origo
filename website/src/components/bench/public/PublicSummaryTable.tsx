import { Fragment, useEffect, useMemo, useState } from 'react';
import type { PublicScenario } from '../types';
import {
  CARD_CLASS,
  formatAllocs,
  formatBytes,
  formatLatencyMs,
  formatPercent,
  formatRpsShort,
  formatUs,
  frameworkColor,
} from '../format';
import { workloadMeta } from '../publicData';

export interface PublicSummaryTableProps {
  scenarios: PublicScenario[];
  allFrameworks: string[];
}

type SortField =
  | 'workload'
  | 'framework'
  | 'rps'
  | 'p50'
  | 'p95'
  | 'p99'
  | 'ram'
  | 'cpu';

function sortValue(s: PublicScenario, field: SortField): string | number {
  switch (field) {
    case 'workload':
      return workloadMeta(s).label;
    case 'framework':
      return s.framework;
    case 'rps':
      return s.throughput.rps.median;
    case 'p50':
      return s.latencyMs.p50;
    case 'p95':
      return s.latencyMs.p95;
    case 'p99':
      return s.latencyMs.p99;
    case 'ram':
      return s.memory.bytesPerReq;
    case 'cpu':
      return s.cpu.usPerReq;
  }
}

export function PublicSummaryTable({
  scenarios,
  allFrameworks,
}: PublicSummaryTableProps) {
  const hasClosed = scenarios.some((s) => s.mode === 'closed');
  const hasOpen = scenarios.some((s) => s.mode === 'open');
  const showFrameworks = allFrameworks.length > 1;

  const [mode, setMode] = useState<'closed' | 'open'>(() =>
    hasClosed ? 'closed' : 'open',
  );
  const [selectedWorkload, setSelectedWorkload] = useState<string>(() =>
    showFrameworks ? 'http-post-json' : 'all',
  );
  const [sortField, setSortField] = useState<SortField>('rps');
  const [sortAsc, setSortAsc] = useState<boolean>(false);
  const [expandedRow, setExpandedRow] = useState<string | null>(null);

  useEffect(() => {
    if (mode === 'closed' && !hasClosed && hasOpen) {
      setMode('open');
    } else if (mode === 'open' && !hasOpen && hasClosed) {
      setMode('closed');
    }
  }, [mode, hasClosed, hasOpen]);

  const workloadsInMode = useMemo(() => {
    const map = new Map<string, string>();
    for (const s of scenarios) {
      if (s.mode !== mode) continue;
      if (!map.has(s.id)) {
        map.set(s.id, workloadMeta(s).shortLabel);
      }
    }
    return [...map.entries()].map(([id, label]) => ({ id, label }));
  }, [scenarios, mode]);

  const activeWorkload = useMemo(() => {
    if (!showFrameworks) return 'all';
    if (selectedWorkload === 'all') return 'all';
    if (workloadsInMode.some((w) => w.id === selectedWorkload)) {
      return selectedWorkload;
    }
    const preferred =
      mode === 'open' ? 'http-post-json-open' : 'http-post-json';
    if (workloadsInMode.some((w) => w.id === preferred)) {
      return preferred;
    }
    return workloadsInMode[0]?.id ?? 'all';
  }, [showFrameworks, selectedWorkload, workloadsInMode, mode]);

  const handleSort = (field: SortField) => {
    if (sortField === field) {
      setSortAsc((a) => !a);
    } else {
      setSortField(field);
      setSortAsc(field === 'workload' || field === 'framework');
    }
  };

  const rows = useMemo(() => {
    const filtered = scenarios.filter(
      (s) =>
        s.mode === mode &&
        (activeWorkload === 'all' || s.id === activeWorkload),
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
  }, [scenarios, mode, activeWorkload, sortField, sortAsc]);

  if (scenarios.length === 0) return null;

  const columns: { key: SortField; label: string; numeric?: boolean }[] = [
    { key: 'workload', label: 'Workload' },
    ...(showFrameworks ? [{ key: 'framework' as const, label: 'Framework' }] : []),
    { key: 'rps', label: 'Req/s', numeric: true },
    { key: 'p50', label: 'p50', numeric: true },
    { key: 'p95', label: 'p95', numeric: true },
    { key: 'p99', label: 'p99', numeric: true },
    { key: 'ram', label: 'RAM / req', numeric: true },
    { key: 'cpu', label: 'CPU / req', numeric: true },
  ];

  const openRate = scenarios.find((s) => s.mode === 'open')?.rateQPS;

  return (
    <section className={CARD_CLASS} aria-label="Benchmark summary table">
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
        <div className="min-w-0">
          <h3 className="m-0 text-sm font-semibold tracking-tight text-fd-foreground">
            Scenario Summary
          </h3>
          <p className="m-0 mt-0.5 text-xs text-fd-muted-foreground">
            Click any row for min, mean, max, RSS, and GC details
          </p>
        </div>

        {hasClosed && hasOpen && (
          <div
            className="inline-flex rounded-lg border border-fd-border bg-fd-background p-0.5 text-xs"
            role="group"
            aria-label="Load profile"
          >
            <button
              type="button"
              onClick={() => {
                setMode('closed');
                setExpandedRow(null);
              }}
              aria-pressed={mode === 'closed'}
              className={`cursor-pointer rounded-md px-2.5 py-1 font-medium transition-colors ${
                mode === 'closed'
                  ? 'bg-fd-primary text-fd-primary-foreground'
                  : 'text-fd-muted-foreground hover:text-fd-foreground'
              }`}
            >
              Peak Throughput
            </button>
            <button
              type="button"
              onClick={() => {
                setMode('open');
                setExpandedRow(null);
              }}
              aria-pressed={mode === 'open'}
              className={`cursor-pointer rounded-md px-2.5 py-1 font-medium transition-colors ${
                mode === 'open'
                  ? 'bg-fd-primary text-fd-primary-foreground'
                  : 'text-fd-muted-foreground hover:text-fd-foreground'
              }`}
            >
              Steady Load{openRate ? ` (${formatRpsShort(openRate)}/s)` : ''}
            </button>
          </div>
        )}
      </div>

      {showFrameworks && workloadsInMode.length > 1 && (
        <div
          className="mb-3 flex flex-wrap gap-1.5"
          role="group"
          aria-label="Filter table by workload"
        >
          {workloadsInMode.map((w) => (
            <button
              key={w.id}
              type="button"
              onClick={() => {
                setSelectedWorkload(w.id);
                setExpandedRow(null);
              }}
              aria-pressed={activeWorkload === w.id}
              className={`cursor-pointer rounded-md border px-2.5 py-1 text-xs font-medium transition-colors ${
                activeWorkload === w.id
                  ? 'border-fd-primary bg-fd-primary text-fd-primary-foreground'
                  : 'border-fd-border bg-fd-background text-fd-muted-foreground hover:text-fd-foreground'
              }`}
            >
              {w.label}
            </button>
          ))}
          <button
            type="button"
            onClick={() => {
              setSelectedWorkload('all');
              setExpandedRow(null);
            }}
            aria-pressed={activeWorkload === 'all'}
            className={`cursor-pointer rounded-md border px-2.5 py-1 text-xs font-medium transition-colors ${
              activeWorkload === 'all'
                ? 'border-fd-primary bg-fd-primary text-fd-primary-foreground'
                : 'border-fd-border bg-fd-background text-fd-muted-foreground hover:text-fd-foreground'
            }`}
          >
            All
          </button>
        </div>
      )}

      <div className="overflow-x-auto rounded-lg border border-fd-border">
        <table className="bench-table w-full min-w-[640px] border-collapse text-left">
          <thead>
            <tr className="border-b border-fd-border bg-fd-muted/60 text-[11px] uppercase tracking-wider text-fd-muted-foreground">
              {columns.map((col) => {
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
                        active ? 'font-semibold text-fd-foreground' : ''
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
              const rowId = `${s.id}::${s.mode}::${s.framework}`;
              const isExpanded = expandedRow === rowId;
              const meta = workloadMeta(s);

              return (
                <Fragment key={rowId}>
                  <tr
                    onClick={() => setExpandedRow(isExpanded ? null : rowId)}
                    aria-expanded={isExpanded}
                    className={`cursor-pointer transition-colors ${
                      isExpanded ? 'bg-fd-accent/40' : 'hover:bg-fd-accent/25'
                    }`}
                  >
                    <td className="whitespace-nowrap">
                      <div className="flex items-center gap-2">
                        <span
                          aria-hidden="true"
                          className="text-[10px] text-fd-muted-foreground"
                        >
                          {isExpanded ? '▾' : '▸'}
                        </span>
                        <div>
                          <div className="font-medium text-fd-foreground">
                            {meta.label}
                          </div>
                          <div className="font-mono text-[10px] text-fd-muted-foreground">
                            {s.method} {s.path}
                          </div>
                        </div>
                      </div>
                    </td>
                    {showFrameworks && (
                      <td className="whitespace-nowrap font-mono text-fd-foreground">
                        <span className="inline-flex items-center gap-1.5">
                          <span
                            className="inline-block size-2 rounded-full"
                            style={{
                              background: frameworkColor(s.framework, allFrameworks),
                            }}
                          />
                          {s.framework}
                        </span>
                      </td>
                    )}
                    <td className="whitespace-nowrap text-right font-mono font-semibold text-fd-foreground tabular-nums">
                      {formatRpsShort(s.throughput.rps.median)}
                    </td>
                    <td className="whitespace-nowrap text-right font-mono text-fd-foreground tabular-nums">
                      {formatLatencyMs(s.latencyMs.p50)}
                    </td>
                    <td className="whitespace-nowrap text-right font-mono text-fd-muted-foreground tabular-nums">
                      {formatLatencyMs(s.latencyMs.p95)}
                    </td>
                    <td className="whitespace-nowrap text-right font-mono font-semibold text-fd-foreground tabular-nums">
                      {formatLatencyMs(s.latencyMs.p99)}
                    </td>
                    <td className="whitespace-nowrap text-right font-mono tabular-nums">
                      <div className="text-fd-foreground">
                        {formatBytes(s.memory.bytesPerReq)}
                      </div>
                      <div className="text-[10px] text-fd-muted-foreground">
                        {formatAllocs(s.memory.allocsPerReq)} allocs
                      </div>
                    </td>
                    <td className="whitespace-nowrap text-right font-mono text-fd-foreground tabular-nums">
                      {formatUs(s.cpu.usPerReq)}
                    </td>
                  </tr>

                  {isExpanded && (
                    <tr className="bg-fd-muted/30">
                      <td colSpan={columns.length} className="px-4 py-3">
                        {meta.tagline && (
                          <div className="mb-2 text-xs text-fd-muted-foreground">
                            {meta.tagline}
                          </div>
                        )}
                        <dl className="m-0 grid grid-cols-2 gap-x-6 gap-y-2 text-xs sm:grid-cols-4 lg:grid-cols-7">
                          <div>
                            <dt className="text-[10px] uppercase tracking-wider text-fd-muted-foreground">
                              Min
                            </dt>
                            <dd className="m-0 mt-0.5 font-mono text-fd-foreground tabular-nums">
                              {formatLatencyMs(s.latencyMs.min)}
                            </dd>
                          </div>
                          <div>
                            <dt className="text-[10px] uppercase tracking-wider text-fd-muted-foreground">
                              Mean
                            </dt>
                            <dd className="m-0 mt-0.5 font-mono text-fd-foreground tabular-nums">
                              {formatLatencyMs(s.latencyMs.mean)}
                            </dd>
                          </div>
                          <div>
                            <dt className="text-[10px] uppercase tracking-wider text-fd-muted-foreground">
                              p90
                            </dt>
                            <dd className="m-0 mt-0.5 font-mono text-fd-foreground tabular-nums">
                              {formatLatencyMs(s.latencyMs.p90)}
                            </dd>
                          </div>
                          <div>
                            <dt className="text-[10px] uppercase tracking-wider text-fd-muted-foreground">
                              Max
                            </dt>
                            <dd className="m-0 mt-0.5 font-mono text-fd-foreground tabular-nums">
                              {formatLatencyMs(s.latencyMs.max)}
                            </dd>
                          </div>
                          <div>
                            <dt className="text-[10px] uppercase tracking-wider text-fd-muted-foreground">
                              Peak RSS
                            </dt>
                            <dd className="m-0 mt-0.5 font-mono text-fd-foreground tabular-nums">
                              {formatBytes(s.memory.rssMaxBytes)}
                            </dd>
                          </div>
                          <div>
                            <dt className="text-[10px] uppercase tracking-wider text-fd-muted-foreground">
                              GC p99 (cycles)
                            </dt>
                            <dd className="m-0 mt-0.5 font-mono text-fd-foreground tabular-nums">
                              {formatUs(s.gc.pauseP99Us)} ({s.gc.cycles})
                            </dd>
                          </div>
                          <div>
                            <dt className="text-[10px] uppercase tracking-wider text-fd-muted-foreground">
                              Errors
                            </dt>
                            <dd className="m-0 mt-0.5 font-mono text-fd-foreground tabular-nums">
                              {formatPercent(s.throughput.errorRate, 2)}
                            </dd>
                          </div>
                        </dl>
                      </td>
                    </tr>
                  )}
                </Fragment>
              );
            })}
          </tbody>
        </table>
      </div>
    </section>
  );
}

import { useMemo } from 'react';
import type { PublicBenchReport, PublicScenario } from '../types';
import {
  PRIMARY_FRAMEWORK,
  formatBytes,
  formatLatencyMs,
  formatRpsShort,
  sortFrameworks,
} from '../format';
import { WorkloadOverviewChart } from './WorkloadOverviewChart';
import { PublicLatencyChart } from './PublicLatencyChart';
import { PublicFootprintRow } from './PublicFootprintRow';
import { PublicSummaryTable } from './PublicSummaryTable';

export interface PublicBenchmarksProps {
  report: PublicBenchReport;
}

function pickPrimaryScenario(
  scenarios: PublicScenario[],
  id: string,
  mode?: 'closed' | 'open',
): PublicScenario | undefined {
  const candidates = scenarios.filter(
    (s) => s.id === id && (!mode || s.mode === mode),
  );
  return (
    candidates.find((s) => s.framework === PRIMARY_FRAMEWORK) ?? candidates[0]
  );
}

function formatShortDate(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toISOString().slice(0, 10);
}

export function PublicBenchmarks({ report }: PublicBenchmarksProps) {
  const allFrameworks = useMemo(() => {
    const set = new Set<string>();
    for (const s of report.scenarios) set.add(s.framework);
    for (const p of report.scaling) set.add(p.framework);
    return sortFrameworks([...set]);
  }, [report]);

  const { meta, scenarios, scaling, startup } = report;

  const isSample = Boolean(
    meta.notes && meta.notes.toUpperCase().includes('SAMPLE'),
  );
  const nonPerfGovernor = Boolean(
    meta.governor && meta.governor !== 'performance',
  );

  const primaryClosed = useMemo(() => {
    const own = scenarios.filter(
      (s) => s.mode === 'closed' && s.framework === PRIMARY_FRAMEWORK,
    );
    return own.length > 0 ? own : scenarios.filter((s) => s.mode === 'closed');
  }, [scenarios]);

  const pingScenario =
    pickPrimaryScenario(scenarios, 'http-ping', 'closed') ??
    [...primaryClosed].sort(
      (a, b) => b.throughput.rps.median - a.throughput.rps.median,
    )[0];

  const postJsonScenario = pickPrimaryScenario(
    scenarios,
    'http-post-json',
    'closed',
  );

  const openScenario =
    pickPrimaryScenario(scenarios, 'http-get-param-open', 'open') ??
    scenarios.find(
      (s) => s.mode === 'open' && s.framework === PRIMARY_FRAMEWORK,
    ) ??
    scenarios.find((s) => s.mode === 'open');

  const peakRps = pingScenario?.throughput.rps.median ?? 0;
  const medianLatency =
    pingScenario?.latencyMs.p50 ?? openScenario?.latencyMs.p50 ?? 0;
  const tailSub = openScenario
    ? `${formatLatencyMs(openScenario.latencyMs.p99)} p99 at ${formatRpsShort(openScenario.rateQPS ?? openScenario.throughput.rps.median)} req/s`
    : pingScenario
      ? `${formatLatencyMs(pingScenario.latencyMs.p99)} p99 at ${pingScenario.concurrency} conn`
      : 'End-to-end HTTP';

  const heroTiles = [
    {
      label: 'Peak Throughput',
      value: `${formatRpsShort(peakRps)} req/s`,
      sub: postJsonScenario
        ? `${formatRpsShort(postJsonScenario.throughput.rps.median)} req/s JSON + validation`
        : 'Compiled HTTP binary',
    },
    {
      label: 'Median Latency',
      value: formatLatencyMs(medianLatency),
      sub: tailSub,
    },
    {
      label: 'Cold Start',
      value: formatLatencyMs(startup.coldStartMs.median),
      sub: 'Ready to serve · Build() once',
    },
    {
      label: 'Idle Memory',
      value: formatBytes(startup.idleRSSBytes),
      sub: `${formatBytes(startup.binaryBytes)} binary · 0 deps`,
    },
  ];

  const shortCommit = meta.commit.slice(0, 7);

  return (
    <div className="not-prose my-6 space-y-5">
      {(isSample || nonPerfGovernor) && (
        <div
          role="note"
          className="flex items-center gap-2.5 rounded-lg border border-fd-warning/40 bg-fd-warning/10 px-3.5 py-2 text-xs text-fd-foreground"
        >
          <span
            className="inline-block size-2 shrink-0 rounded-full bg-fd-warning"
            aria-hidden="true"
          />
          <span>
            {isSample
              ? 'Illustrative sample dataset — run just bench-publish to populate measured hardware numbers.'
              : `Preliminary laptop run (${meta.governor} CPU governor) — dedicated benchmark machine numbers coming next.`}
          </span>
        </div>
      )}

      <section aria-label="Headline benchmark numbers">
        <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
          {heroTiles.map((tile) => (
            <div
              key={tile.label}
              className="min-w-0 rounded-xl border border-fd-border bg-fd-card/60 p-4"
            >
              <div className="text-[11px] font-medium uppercase tracking-wider text-fd-muted-foreground">
                {tile.label}
              </div>
              <div className="mt-1 font-mono text-lg font-semibold tracking-tight text-fd-foreground sm:text-xl tabular-nums">
                {tile.value}
              </div>
              <div className="mt-1 text-xs text-fd-muted-foreground">{tile.sub}</div>
            </div>
          ))}
        </div>
      </section>

      <WorkloadOverviewChart scenarios={scenarios} allFrameworks={allFrameworks} />

      <PublicLatencyChart scenarios={scenarios} allFrameworks={allFrameworks} />

      <PublicFootprintRow
        scaling={scaling}
        startup={startup}
        frameworkStartups={report.frameworkStartups}
        allFrameworks={allFrameworks}
      />

      <PublicSummaryTable scenarios={scenarios} allFrameworks={allFrameworks} />

      <footer className="rounded-lg border border-fd-border bg-fd-card/40 px-3.5 py-2 font-mono text-[11px] text-fd-muted-foreground">
        {[
          meta.cpuModel,
          meta.goVersion,
          meta.ohaVersion,
          `c=${meta.config.concurrency} × ${meta.config.runs} runs`,
          `${shortCommit}${meta.dirty ? '*' : ''}`,
          formatShortDate(meta.generatedAt),
        ]
          .filter(Boolean)
          .join(' · ')}
      </footer>
    </div>
  );
}

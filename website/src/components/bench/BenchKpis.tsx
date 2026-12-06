import type { Scenario, Startup } from './types';
import {
  formatAllocs,
  formatBytes,
  formatDelta,
  formatLatencyMs,
  formatPercent,
  formatRpsShort,
  formatSpread,
  formatUs,
  type DeltaBadge,
} from './format';

export interface BenchKpisProps {
  scenario: Scenario;
  baseline?: Scenario;
  startup: Startup;
}

function DeltaPill({ delta }: { delta: DeltaBadge | null }) {
  if (!delta) return null;
  const toneClass =
    delta.tone === 'better'
      ? 'bg-fd-success/15 text-fd-foreground border-fd-success/40'
      : delta.tone === 'worse'
        ? 'bg-fd-warning/15 text-fd-foreground border-fd-warning/40'
        : 'bg-fd-muted text-fd-muted-foreground border-fd-border';

  return (
    <span
      className={`mt-1.5 inline-flex items-center rounded-md border px-1.5 py-0.5 font-mono text-[11px] leading-tight ${toneClass}`}
    >
      {delta.label}
    </span>
  );
}

export function BenchKpis({ scenario, baseline, startup }: BenchKpisProps) {
  const rpsSpread = formatSpread(scenario.throughput.rps);

  const tiles: {
    label: string;
    value: string;
    sub: string;
    delta: DeltaBadge | null;
  }[] = [
    {
      label: 'Throughput',
      value: `${formatRpsShort(scenario.throughput.rps.median)} req/s`,
      sub: `± ${formatRpsShort(rpsSpread)} across ${scenario.runs} runs`,
      delta: formatDelta(
        scenario.throughput.rps.median,
        baseline?.throughput.rps.median,
        false,
      ),
    },
    {
      label: 'p99 Latency',
      value: formatLatencyMs(scenario.latencyMs.p99),
      sub: `p50 ${formatLatencyMs(scenario.latencyMs.p50)} · p99.9 ${formatLatencyMs(scenario.latencyMs.p999)}`,
      delta: formatDelta(scenario.latencyMs.p99, baseline?.latencyMs.p99, true),
    },
    {
      label: 'CPU / Request',
      value: formatUs(scenario.cpu.usPerReq),
      sub: `${scenario.cpu.coresAvg.toFixed(2)} cores avg · max ${scenario.cpu.coresMax.toFixed(2)}`,
      delta: formatDelta(scenario.cpu.usPerReq, baseline?.cpu.usPerReq, true),
    },
    {
      label: 'Heap / Request',
      value: formatBytes(scenario.memory.bytesPerReq),
      sub: `heap peak ${formatBytes(scenario.memory.heapInuseBytes.max)}`,
      delta: formatDelta(
        scenario.memory.bytesPerReq,
        baseline?.memory.bytesPerReq,
        true,
      ),
    },
    {
      label: 'Allocs / Request',
      value: formatAllocs(scenario.memory.allocsPerReq),
      sub: `GC CPU ${formatPercent(scenario.gc.cpuFraction, 1)} · ${scenario.gc.cycles} cycles`,
      delta: formatDelta(
        scenario.memory.allocsPerReq,
        baseline?.memory.allocsPerReq,
        true,
      ),
    },
    {
      label: 'Idle RSS',
      value: formatBytes(startup.idleRSSBytes),
      sub: `peak RSS ${formatBytes(scenario.memory.rssBytes.max)}`,
      delta: null,
    },
  ];

  return (
    <section aria-label={`Key metrics for ${scenario.title}`}>
      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-3">
        {tiles.map((tile) => (
          <div
            key={tile.label}
            className="flex min-w-0 flex-col justify-between rounded-xl border border-fd-border bg-fd-card/60 p-4"
          >
            <div>
              <div className="text-[11px] font-medium uppercase tracking-wider text-fd-muted-foreground">
                {tile.label}
              </div>
              <div className="mt-1 font-mono text-xl font-semibold tracking-tight text-fd-foreground sm:text-2xl">
                {tile.value}
              </div>
              <div className="mt-1 text-xs text-fd-muted-foreground">{tile.sub}</div>
            </div>
            <div>
              <DeltaPill delta={tile.delta} />
            </div>
          </div>
        ))}
      </div>
    </section>
  );
}

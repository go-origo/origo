import type { Meta } from './types';
import { CARD_CLASS, formatBytes } from './format';

export interface BenchMetaProps {
  meta: Meta;
}

function formatGeneratedAt(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toISOString().replace('T', ' ').replace(/\.\d+Z$/, ' UTC');
}

function formatOhaVersion(version: string): string {
  const trimmed = version.trim();
  if (!trimmed || trimmed === 'unavailable') return 'unavailable';
  return /^oha\b/i.test(trimmed) ? trimmed : `oha ${trimmed}`;
}

export function BenchMeta({ meta }: BenchMetaProps) {
  const isSample = Boolean(meta.notes && meta.notes.toUpperCase().includes('SAMPLE'));
  const nonPerfGovernor = Boolean(meta.governor && meta.governor !== 'performance');

  const items: { label: string; value: string; mono?: boolean }[] = [
    { label: 'CPU', value: meta.cpuModel },
    {
      label: 'Cores / Pinning',
      value: [
        `${meta.cpus} logical`,
        `GOMAXPROCS=${meta.gomaxprocs}`,
        meta.serverCPUs ? `server:${meta.serverCPUs}` : null,
        meta.loadCPUs ? `load:${meta.loadCPUs}` : null,
      ]
        .filter(Boolean)
        .join(' · '),
      mono: true,
    },
    ...(meta.memoryBytes
      ? [{ label: 'Memory', value: formatBytes(meta.memoryBytes), mono: true }]
      : []),
    {
      label: 'Governor',
      value: meta.governor ?? 'unknown',
      mono: true,
    },
    {
      label: 'Go / Kernel',
      value: `${meta.goVersion} · ${meta.os}/${meta.arch} (${meta.kernel})`,
      mono: true,
    },
    {
      label: 'Commit',
      value: `${meta.commit}${meta.dirty ? ' (dirty)' : ''}`,
      mono: true,
    },
    {
      label: 'Load Generator',
      value: formatOhaVersion(meta.ohaVersion),
      mono: true,
    },
    {
      label: 'Run Config',
      value: [
        `warmup ${meta.config.warmup}`,
        `duration ${meta.config.duration}`,
        `${meta.config.runs} runs`,
        `c=${meta.config.concurrency}`,
        meta.config.rateQPS ? `open=${meta.config.rateQPS.toLocaleString()} QPS` : null,
      ]
        .filter(Boolean)
        .join(' · '),
      mono: true,
    },
    {
      label: 'Generated',
      value: formatGeneratedAt(meta.generatedAt),
      mono: true,
    },
  ];

  return (
    <section aria-label="Benchmark environment and methodology" className="space-y-3">
      {(isSample || nonPerfGovernor) && (
        <div
          role="alert"
          className="rounded-xl border border-fd-warning/50 bg-fd-warning/10 px-4 py-3 text-sm text-fd-foreground"
        >
          <div className="flex flex-wrap items-center gap-2 font-semibold">
            <span className="inline-block size-2 rounded-full bg-fd-warning" aria-hidden="true" />
            <span>
              {isSample ? 'Sample benchmark dataset' : 'Non-performance CPU governor'}
            </span>
          </div>
          <div className="mt-1 space-y-1 text-xs text-fd-muted-foreground">
            {isSample && (
              <p className="m-0">
                <strong className="text-fd-foreground">{meta.notes}</strong> — Numbers below are
                illustrative placeholders matching the runner schema until a real run is published
                to <code className="text-[11px]">website/src/data/bench/latest.json</code>.
              </p>
            )}
            {nonPerfGovernor && (
              <p className="m-0">
                CPU scaling governor reported{' '}
                <code className="text-[11px]">{meta.governor}</code> instead of{' '}
                <code className="text-[11px]">performance</code>. Frequency scaling can add noise
                to tail latency and throughput.
              </p>
            )}
          </div>
        </div>
      )}

      <div className={CARD_CLASS}>
        <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
          <h3 className="m-0 text-sm font-semibold tracking-tight text-fd-foreground">
            Environment &amp; Run Parameters
          </h3>
          {meta.host && (
            <span className="rounded-md border border-fd-border bg-fd-background px-2 py-0.5 font-mono text-[11px] text-fd-muted-foreground">
              {meta.host}
            </span>
          )}
        </div>
        <dl className="m-0 grid grid-cols-1 gap-x-6 gap-y-2.5 sm:grid-cols-2 lg:grid-cols-4">
          {items.map((item) => (
            <div key={item.label} className="min-w-0">
              <dt className="text-[11px] font-medium uppercase tracking-wider text-fd-muted-foreground">
                {item.label}
              </dt>
              <dd
                className={`m-0 mt-0.5 break-words text-xs text-fd-foreground ${
                  item.mono ? 'font-mono' : 'font-medium'
                }`}
              >
                {item.value}
              </dd>
            </div>
          ))}
        </dl>
      </div>
    </section>
  );
}

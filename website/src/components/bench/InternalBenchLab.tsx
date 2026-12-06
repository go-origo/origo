import { useEffect, useRef, useState, type ChangeEvent } from 'react';
import { withBase } from '@/lib/shared';
import type { BenchReport } from './types';
import { BenchDashboard } from './BenchDashboard';

function isBenchReport(value: unknown): value is BenchReport {
  if (typeof value !== 'object' || value === null) return false;
  const candidate = value as Partial<BenchReport>;
  return (
    candidate.schemaVersion === 1 &&
    Array.isArray(candidate.scenarios) &&
    typeof candidate.meta === 'object' &&
    candidate.meta !== null &&
    typeof candidate.startup === 'object' &&
    candidate.startup !== null
  );
}

export function InternalBenchLab() {
  const [defaultReport, setDefaultReport] = useState<BenchReport | null>(null);
  const [customReport, setCustomReport] = useState<BenchReport | null>(null);
  const [sourceName, setSourceName] = useState<string>('latest.json');
  const [loading, setLoading] = useState<boolean>(true);
  const [fetchError, setFetchError] = useState<string | null>(null);
  const [uploadError, setUploadError] = useState<string | null>(null);
  const fileInputRef = useRef<HTMLInputElement>(null);

  useEffect(() => {
    const controller = new AbortController();
    const url = withBase('/internal/bench-data.json');

    fetch(url, { signal: controller.signal })
      .then(async (res) => {
        if (!res.ok) {
          throw new Error(`HTTP ${res.status} fetching ${url}`);
        }
        return (await res.json()) as unknown;
      })
      .then((data) => {
        if (!isBenchReport(data)) {
          throw new Error('Invalid benchmark report schema in bench-data.json');
        }
        setDefaultReport(data);
        setFetchError(null);
      })
      .catch((err: unknown) => {
        if (controller.signal.aborted) return;
        setFetchError(
          err instanceof Error ? err.message : 'Failed to load benchmark dataset',
        );
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setLoading(false);
        }
      });

    return () => controller.abort();
  }, []);

  const handleFileChange = async (e: ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0];
    e.target.value = '';
    if (!file) return;

    try {
      const text = await file.text();
      const parsed = JSON.parse(text) as unknown;
      if (!isBenchReport(parsed)) {
        setUploadError(
          `"${file.name}" is not a valid schemaVersion 1 benchmark report.`,
        );
        return;
      }
      setUploadError(null);
      setCustomReport(parsed);
      setSourceName(file.name);
    } catch (err) {
      setUploadError(
        err instanceof Error ? err.message : `Failed to parse "${file.name}"`,
      );
    }
  };

  const resetToDefault = () => {
    setCustomReport(null);
    setUploadError(null);
    setSourceName('latest.json');
  };

  const activeReport = customReport ?? defaultReport;

  return (
    <div className="space-y-6">
      <header className="rounded-xl border border-fd-border bg-fd-card/60 p-4 sm:p-5">
        <div className="flex flex-col gap-4 lg:flex-row lg:items-center lg:justify-between">
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2">
              <h1 className="m-0 text-xl font-bold tracking-tight text-fd-foreground sm:text-2xl">
                Internal Benchmark Telemetry
              </h1>
              <span className="rounded-md border border-fd-border bg-fd-secondary px-2 py-0.5 font-mono text-[11px] font-medium text-fd-secondary-foreground">
                Internal · Team View
              </span>
              <span className="rounded-md border border-fd-border bg-fd-background px-2 py-0.5 font-mono text-[11px] text-fd-muted-foreground">
                Dataset: {sourceName}
              </span>
            </div>
            <p className="m-0 mt-1 text-xs text-fd-muted-foreground">
              Full engineering diagnostics: HDR percentiles, histograms, GC &amp; memory timelines,
              per-package Go microbenchmarks, and local report inspection.
            </p>
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <input
              ref={fileInputRef}
              type="file"
              accept=".json,application/json"
              onChange={handleFileChange}
              className="sr-only"
              aria-label="Load local benchmark JSON report"
            />
            <button
              type="button"
              onClick={() => fileInputRef.current?.click()}
              className="cursor-pointer rounded-lg border border-fd-border bg-fd-primary px-3 py-1.5 text-xs font-medium text-fd-primary-foreground transition-opacity hover:opacity-90"
            >
              Load JSON report
            </button>
            {customReport && (
              <button
                type="button"
                onClick={resetToDefault}
                className="cursor-pointer rounded-lg border border-fd-border bg-fd-background px-3 py-1.5 text-xs font-medium text-fd-foreground transition-colors hover:bg-fd-accent"
              >
                Reset to latest.json
              </button>
            )}
            <a
              href={withBase('/docs/guides/benchmarks')}
              className="rounded-lg border border-fd-border bg-fd-background px-3 py-1.5 text-xs font-medium text-fd-muted-foreground transition-colors hover:text-fd-foreground"
            >
              Public docs view →
            </a>
          </div>
        </div>

        {uploadError && (
          <div
            role="alert"
            className="mt-3 rounded-lg border border-fd-error/40 bg-fd-error/10 px-3 py-2 text-xs text-fd-foreground"
          >
            {uploadError}
          </div>
        )}
      </header>

      {loading && !activeReport ? (
        <div className="rounded-xl border border-dashed border-fd-border bg-fd-card/30 px-6 py-16 text-center text-sm text-fd-muted-foreground">
          Loading benchmark telemetry…
        </div>
      ) : fetchError && !activeReport ? (
        <div
          role="alert"
          className="rounded-xl border border-fd-warning/50 bg-fd-warning/10 p-5 text-sm text-fd-foreground"
        >
          <div className="font-semibold">Could not load default dataset</div>
          <p className="mt-1 text-xs text-fd-muted-foreground">
            {fetchError}. You can still inspect any local{' '}
            <code className="text-[11px]">bench/results/*.json</code> file using{' '}
            <strong>Load JSON report</strong> above.
          </p>
        </div>
      ) : activeReport ? (
        <BenchDashboard report={activeReport} />
      ) : null}
    </div>
  );
}

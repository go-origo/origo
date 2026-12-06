import { useEffect, useState } from 'react';
import type { Scenario, Stat } from './types';

const EXTRA_SERIES_COLORS = [
  'var(--bench-series-1)',
  'var(--bench-series-2)',
  'var(--bench-series-3)',
  'var(--bench-series-4)',
  'var(--bench-series-5)',
  'var(--bench-series-6)',
] as const;

export const BASELINE_FRAMEWORK = 'net/http';
export const PRIMARY_FRAMEWORK = 'origo';

/** Deterministic categorical color for a framework name. */
export function frameworkColor(framework: string, allFrameworks?: string[]): string {
  if (framework === PRIMARY_FRAMEWORK) return 'var(--bench-series-origo)';
  if (framework === BASELINE_FRAMEWORK) return 'var(--bench-series-baseline)';
  const others = (allFrameworks ?? []).filter(
    (f) => f !== PRIMARY_FRAMEWORK && f !== BASELINE_FRAMEWORK,
  );
  const idx = others.indexOf(framework);
  if (idx >= 0) return EXTRA_SERIES_COLORS[idx % EXTRA_SERIES_COLORS.length];
  let hash = 0;
  for (let i = 0; i < framework.length; i++) {
    hash = (hash * 31 + framework.charCodeAt(i)) >>> 0;
  }
  return EXTRA_SERIES_COLORS[hash % EXTRA_SERIES_COLORS.length];
}

export function sortFrameworks(frameworks: string[]): string[] {
  return [...frameworks].sort((a, b) => {
    if (a === PRIMARY_FRAMEWORK) return -1;
    if (b === PRIMARY_FRAMEWORK) return 1;
    if (a === BASELINE_FRAMEWORK) return -1;
    if (b === BASELINE_FRAMEWORK) return 1;
    return a.localeCompare(b);
  });
}

export function scenarioKey(s: Pick<Scenario, 'id' | 'mode'>): string {
  return `${s.id}::${s.mode}`;
}

export function formatRps(rps: number): string {
  if (!Number.isFinite(rps)) return '—';
  if (rps >= 1_000_000) return `${(rps / 1_000_000).toFixed(2)}M req/s`;
  if (rps >= 10_000) return `${(rps / 1_000).toFixed(1)}k req/s`;
  if (rps >= 1_000) return `${(rps / 1_000).toFixed(2)}k req/s`;
  return `${Math.round(rps)} req/s`;
}

export function formatRpsShort(rps: number): string {
  if (!Number.isFinite(rps)) return '—';
  if (rps >= 1_000_000) return `${(rps / 1_000_000).toFixed(2)}M`;
  if (rps >= 10_000) return `${(rps / 1_000).toFixed(1)}k`;
  if (rps >= 1_000) return `${(rps / 1_000).toFixed(2)}k`;
  return `${Math.round(rps)}`;
}

export function formatSpread(stat: Stat): number {
  return (stat.max - stat.min) / 2;
}

export function formatLatencyMs(ms: number): string {
  if (!Number.isFinite(ms)) return '—';
  if (ms < 1) {
    const us = ms * 1000;
    return us < 10 ? `${us.toFixed(1)} µs` : `${Math.round(us)} µs`;
  }
  if (ms < 10) return `${ms.toFixed(2)} ms`;
  if (ms < 100) return `${ms.toFixed(1)} ms`;
  if (ms < 1000) return `${Math.round(ms)} ms`;
  return `${(ms / 1000).toFixed(2)} s`;
}

export function formatUs(us: number): string {
  if (!Number.isFinite(us)) return '—';
  if (us < 10) return `${us.toFixed(2)} µs`;
  if (us < 100) return `${us.toFixed(1)} µs`;
  if (us < 1000) return `${Math.round(us)} µs`;
  return `${(us / 1000).toFixed(2)} ms`;
}

export function formatNs(ns: number): string {
  if (!Number.isFinite(ns)) return '—';
  if (ns < 1_000) return `${ns < 100 ? ns.toFixed(1) : Math.round(ns)} ns`;
  if (ns < 1_000_000) return `${(ns / 1_000).toFixed(ns < 10_000 ? 2 : 1)} µs`;
  if (ns < 1_000_000_000) return `${(ns / 1_000_000).toFixed(2)} ms`;
  return `${(ns / 1_000_000_000).toFixed(2)} s`;
}

export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes)) return '—';
  if (bytes === 0) return '0 B';
  if (bytes < 1024) return `${Math.round(bytes)} B`;
  if (bytes < 1024 * 1024) {
    const kib = bytes / 1024;
    return `${kib < 10 ? kib.toFixed(2) : kib.toFixed(1)} KiB`;
  }
  if (bytes < 1024 * 1024 * 1024) {
    const mib = bytes / (1024 * 1024);
    return `${mib < 10 ? mib.toFixed(2) : mib.toFixed(1)} MiB`;
  }
  return `${(bytes / (1024 * 1024 * 1024)).toFixed(2)} GiB`;
}

export function formatCount(n: number): string {
  if (!Number.isFinite(n)) return '—';
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(2)}M`;
  if (n >= 10_000) return `${(n / 1_000).toFixed(1)}k`;
  if (n >= 1_000) return `${(n / 1_000).toFixed(2)}k`;
  return Number.isInteger(n) ? `${n}` : n.toFixed(1);
}

export function formatAllocs(n: number): string {
  if (!Number.isFinite(n)) return '—';
  return n < 10 && !Number.isInteger(n) ? n.toFixed(1) : Math.round(n).toLocaleString();
}

export function formatMultiplier(
  value: number,
  ref: number | undefined,
  lowerIsBetter = false,
): string | null {
  if (
    ref === undefined ||
    !Number.isFinite(value) ||
    !Number.isFinite(ref) ||
    value <= 0 ||
    ref <= 0
  ) {
    return null;
  }
  const ratio = lowerIsBetter ? ref / value : value / ref;
  return `${ratio.toFixed(2)}×`;
}

export function formatPercent(frac: number, digits = 2): string {
  if (!Number.isFinite(frac)) return '—';
  return `${(frac * 100).toFixed(digits)}%`;
}

export function shortPkg(pkg: string): string {
  const parts = pkg.split('/');
  return parts[parts.length - 1] || pkg;
}

export interface DeltaBadge {
  label: string;
  tone: 'better' | 'worse' | 'neutral';
}

export function formatDelta(
  value: number,
  baseline: number | undefined,
  lowerIsBetter: boolean,
): DeltaBadge | null {
  if (baseline === undefined || !Number.isFinite(baseline) || baseline === 0) return null;
  const pct = ((value - baseline) / Math.abs(baseline)) * 100;
  const sign = pct > 0 ? '+' : '';
  const abs = Math.abs(pct);
  const label = `${sign}${abs >= 10 ? pct.toFixed(1) : pct.toFixed(1)}% vs ${BASELINE_FRAMEWORK}`;
  if (abs < 1.5) return { label, tone: 'neutral' };
  const isBetter = lowerIsBetter ? pct < 0 : pct > 0;
  return { label, tone: isBetter ? 'better' : 'worse' };
}

/** HDR log-nines transform: p in [0, 100) -> -log10(1 - p/100). */
export function percentileToNines(p: number): number {
  const clamped = Math.min(99.999, Math.max(0, p));
  return -Math.log10(1 - clamped / 100);
}

export const HDR_TICKS = [
  { p: 50, nines: percentileToNines(50), label: '50' },
  { p: 90, nines: percentileToNines(90), label: '90' },
  { p: 99, nines: percentileToNines(99), label: '99' },
  { p: 99.9, nines: percentileToNines(99.9), label: '99.9' },
  { p: 99.99, nines: percentileToNines(99.99), label: '99.99' },
] as const;

export function ninesTickLabel(nines: number): string {
  for (const t of HDR_TICKS) {
    if (Math.abs(t.nines - nines) < 0.05) return `${t.label}%`;
  }
  const p = (1 - 10 ** -nines) * 100;
  return `${p.toFixed(2)}%`;
}

/** Client-only mount guard so Recharts ResponsiveContainer never triggers SSR measurement warnings. */
export function useMounted(): boolean {
  const [mounted, setMounted] = useState(false);
  useEffect(() => {
    setMounted(true);
  }, []);
  return mounted;
}

export const TOOLTIP_SURFACE_CLASS =
  'rounded-lg border border-fd-border bg-fd-popover px-3 py-2 text-xs text-fd-popover-foreground shadow-md';

export const CARD_CLASS =
  'rounded-xl border border-fd-border bg-fd-card/60 p-4 sm:p-5';

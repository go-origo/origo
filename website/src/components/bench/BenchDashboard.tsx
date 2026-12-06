import { useMemo, useState } from 'react';
import type { BenchReport, Scenario } from './types';
import {
  BASELINE_FRAMEWORK,
  PRIMARY_FRAMEWORK,
  formatRpsShort,
  scenarioKey,
  sortFrameworks,
} from './format';
import { BenchMeta } from './BenchMeta';
import { BenchKpis } from './BenchKpis';
import { LatencyPercentiles } from './LatencyPercentiles';
import { LatencyHistogram } from './LatencyHistogram';
import { ScalingChart } from './ScalingChart';
import { ResourceTimeline } from './ResourceTimeline';
import { MicroBenchChart } from './MicroBenchChart';
import { ScenarioTable } from './ScenarioTable';
import { StartupStats } from './StartupStats';
import { SoakTimeline } from './SoakTimeline';

export interface BenchDashboardProps {
  report: BenchReport;
}

interface ScenarioGroup {
  key: string;
  id: string;
  title: string;
  description?: string;
  channel: Scenario['channel'];
  mode: Scenario['mode'];
  method: string;
  path: string;
  rateQPS?: number;
  entries: Scenario[];
  hasBaseline: boolean;
}

export function BenchDashboard({ report }: BenchDashboardProps) {
  const allFrameworks = useMemo(() => {
    const set = new Set<string>();
    for (const s of report.scenarios) set.add(s.framework);
    for (const p of report.scaling) set.add(p.framework);
    return sortFrameworks([...set]);
  }, [report]);

  const groups: ScenarioGroup[] = useMemo(() => {
    const map = new Map<string, ScenarioGroup>();
    for (const s of report.scenarios) {
      const key = scenarioKey(s);
      const existing = map.get(key);
      if (existing) {
        existing.entries.push(s);
        if (s.framework === BASELINE_FRAMEWORK) existing.hasBaseline = true;
      } else {
        map.set(key, {
          key,
          id: s.id,
          title: s.title,
          description: s.description,
          channel: s.channel,
          mode: s.mode,
          method: s.method,
          path: s.path,
          rateQPS: s.rateQPS,
          entries: [s],
          hasBaseline: s.framework === BASELINE_FRAMEWORK,
        });
      }
    }
    return [...map.values()];
  }, [report.scenarios]);

  const scenarioTitles = useMemo(() => {
    const map: Record<string, string> = {};
    for (const g of groups) map[g.id] = g.title;
    return map;
  }, [groups]);

  // Default to http-get-param (has baseline + scaling) if present, else first group
  const defaultKey = useMemo(() => {
    const preferred = groups.find((g) => g.id === 'http-get-param' && g.mode === 'closed');
    return preferred?.key ?? groups[0]?.key ?? '';
  }, [groups]);

  const [selectedKey, setSelectedKey] = useState<string>(defaultKey);

  const activeGroup = useMemo(
    () => groups.find((g) => g.key === selectedKey) ?? groups[0],
    [groups, selectedKey],
  );

  const primaryScenario = useMemo(() => {
    if (!activeGroup) return undefined;
    return (
      activeGroup.entries.find((s) => s.framework === PRIMARY_FRAMEWORK) ??
      activeGroup.entries[0]
    );
  }, [activeGroup]);

  const baselineScenario = useMemo(() => {
    if (!activeGroup || !primaryScenario) return undefined;
    if (primaryScenario.framework === BASELINE_FRAMEWORK) return undefined;
    return activeGroup.entries.find((s) => s.framework === BASELINE_FRAMEWORK);
  }, [activeGroup, primaryScenario]);

  return (
    <div className="not-prose my-6 space-y-6">
      <BenchMeta meta={report.meta} />

      {groups.length > 0 && activeGroup && primaryScenario && (
        <div className="space-y-4">
          <div className="rounded-xl border border-fd-border bg-fd-card/60 p-4">
            <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
              <div className="min-w-0">
                <label
                  htmlFor="bench-scenario-select"
                  className="block text-[11px] font-medium uppercase tracking-wider text-fd-muted-foreground"
                >
                  Selected Scenario
                </label>
                <div className="mt-1 flex flex-wrap items-center gap-2">
                  <select
                    id="bench-scenario-select"
                    value={activeGroup.key}
                    onChange={(e) => setSelectedKey(e.target.value)}
                    className="max-w-full cursor-pointer rounded-lg border border-fd-border bg-fd-background px-3 py-1.5 text-sm font-semibold text-fd-foreground focus:outline-none focus:ring-2 focus:ring-fd-ring"
                  >
                    {groups.map((g) => (
                      <option key={g.key} value={g.key}>
                        {g.title} ({g.mode === 'open' && g.rateQPS ? `open ${formatRpsShort(g.rateQPS)} QPS` : 'closed'})
                        {g.hasBaseline ? ' · vs net/http' : ''}
                      </option>
                    ))}
                  </select>
                  <span className="rounded-md border border-fd-border bg-fd-background px-2 py-1 font-mono text-[11px] text-fd-muted-foreground">
                    {activeGroup.method} {activeGroup.path}
                  </span>
                  <span className="rounded-md border border-fd-border bg-fd-secondary px-2 py-1 font-mono text-[11px] uppercase text-fd-secondary-foreground">
                    {activeGroup.channel}
                  </span>
                  {activeGroup.hasBaseline && (
                    <span className="rounded-md border border-fd-info/40 bg-fd-info/10 px-2 py-1 font-mono text-[11px] text-fd-foreground">
                      vs {BASELINE_FRAMEWORK}
                    </span>
                  )}
                </div>
                {activeGroup.description && (
                  <p className="m-0 mt-2 text-xs text-fd-muted-foreground">
                    {activeGroup.description}
                  </p>
                )}
              </div>
            </div>
          </div>

          <BenchKpis
            scenario={primaryScenario}
            baseline={baselineScenario}
            startup={report.startup}
          />

          <div className="grid grid-cols-1 gap-4 xl:grid-cols-2">
            <LatencyPercentiles
              scenarios={activeGroup.entries}
              allFrameworks={allFrameworks}
            />
            <LatencyHistogram
              scenarios={activeGroup.entries}
              allFrameworks={allFrameworks}
            />
          </div>

          <ResourceTimeline
            scenarios={activeGroup.entries}
            allFrameworks={allFrameworks}
          />
        </div>
      )}

      <ScalingChart
        points={report.scaling}
        preferredScenarioId={activeGroup?.id}
        scenarioTitles={scenarioTitles}
        allFrameworks={allFrameworks}
      />

      <ScenarioTable
        scenarios={report.scenarios}
        selectedKey={activeGroup?.key}
        onSelectScenario={setSelectedKey}
        allFrameworks={allFrameworks}
      />

      <MicroBenchChart benches={report.micro} />

      <StartupStats
        startup={report.startup}
        frameworkStartups={report.frameworkStartups}
        allFrameworks={allFrameworks}
      />

      <SoakTimeline soak={report.soak} />
    </div>
  );
}

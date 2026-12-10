import { useQuery } from '@tanstack/react-query';

export type MetricKey = 'solar' | 'charge' | 'discharge' | 'import' | 'export';

export interface Metric {
  key: MetricKey;
  label: string;
  accField: string;
  limitColumn: 'pv_limit_kw' | 'battery_limit_kw' | 'grid_limit_kw';
}

export interface System {
  id: string;
  name: string;
  firstDay: string;
  lastDay: string;
  inverterKw: number | null;
  hasBattery: boolean | null;
  isSiteTotal: boolean;
  units: string[] | null;
  confidence: string | null;
  pvLimitKw: number;
  batteryLimitKw: number;
  gridLimitKw: number;
}

export interface Day {
  day: string;
  readings: number;
  anomalies: number;
}

/** One metric's readings for a day, plus one reading either side of it. Times are epoch ms. */
export interface Series {
  dayStart: number;
  dayEnd: number;
  t: number[];
  /** Counter value (kWh). */
  acc: (number | null)[];
  /** Instantaneous power (kW). */
  inst: (number | null)[];
}

export type AnomalyClass = 'zero' | 'zero_leading' | 'max64' | 'blip' | 'reset' | 'jump' | 'out_of_sync';

export interface Anomaly {
  metric: MetricKey;
  class: AnomalyClass;
  level: string | null;
  detectedBy: string | null;
  start: number;
  end: number;
  readings: number | null;
  magnitudeKwh: number | null;
  detail: unknown;
}

async function get<T>(path: string): Promise<T> {
  const res = await fetch(path);
  if (!res.ok) throw new Error(`${path}: ${res.status} ${await res.text()}`);
  return res.json() as Promise<T>;
}

export const useMetrics = () =>
  useQuery({ queryKey: ['metrics'], queryFn: () => get<Metric[]>('/api/metrics'), staleTime: Infinity });

export const useSystems = () =>
  useQuery({ queryKey: ['systems'], queryFn: () => get<System[]>('/api/systems'), staleTime: Infinity });

export const useDays = (system: string | null) =>
  useQuery({
    queryKey: ['days', system],
    queryFn: () => get<Day[]>(`/api/days?system=${encodeURIComponent(system!)}`),
    enabled: !!system,
    staleTime: Infinity,
  });

export const useSeries = (system: string | null, day: string, metric: MetricKey) =>
  useQuery({
    queryKey: ['series', system, day, metric],
    queryFn: () =>
      get<Series>(
        `/api/series?system=${encodeURIComponent(system!)}&day=${day}&metric=${metric}`,
      ),
    enabled: !!system,
    staleTime: Infinity,
    placeholderData: (prev) => prev,
  });

export const useAnomalies = (system: string | null) =>
  useQuery({
    queryKey: ['anomalies', system],
    queryFn: () => get<Anomaly[]>(`/api/anomalies?system=${encodeURIComponent(system!)}`),
    enabled: !!system,
  });

/** How a counter's instantaneous power normally relates to it, from precompute (see detect.Baseline). */
export interface Baseline {
  metric: MetricKey;
  kind: 'normal' | 'scaled' | 'no_reference' | 'few';
  /** Median instantaneous energy / counter energy over 30-minute windows. */
  ratio: number;
  p25: number;
  p75: number;
  /** Share of windows where instantaneous energy was under 10% of the counter's. */
  noRef: number;
  windows: number;
}

export const useBaselines = (system: string | null) =>
  useQuery({
    queryKey: ['baselines', system],
    queryFn: () => get<Baseline[]>(`/api/baselines?system=${encodeURIComponent(system!)}`),
    enabled: !!system,
  });

/** The power limit (kW) that applies to a metric on a system. */
export function limitFor(system: System | undefined, metric: Metric | undefined): number {
  if (!system || !metric) return 300;
  switch (metric.limitColumn) {
    case 'pv_limit_kw':
      return system.pvLimitKw;
    case 'battery_limit_kw':
      return system.batteryLimitKw;
    case 'grid_limit_kw':
      return system.gridLimitKw;
  }
}

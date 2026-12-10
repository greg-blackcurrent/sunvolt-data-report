// Turns a day's raw readings into what the chart draws: accumulator power, bad-reading flags, and the energy
// view's raw and virtual accumulators. See data-debugger-plan.md, "Daily chart".

import type { Series } from './api';

export const HUGE = 1.8e17;
/** kWh a counter may move beyond the rate limit (or backwards) before a step counts as out of range. It covers
 * counter quantization over short intervals: 0.1 kWh in 3 s is 120 kW. */
export const SLACK_KWH = 0.25;
/** Instantaneous power isn't integrated across gaps longer than this. */
export const MAX_GAP_MS = 10 * 60e3;

const H = 3600e3;

export type PowerMode = 'changes' | 'pairwise';

/**
 * Why a reading is excluded:
 * - zero: the counter read exactly 0 (Modbus blip)
 * - max64: the counter read above 1.8e17 (Modbus blip)
 * - range: the step to it is negative or faster than the limit
 * - missing: the reading has no value for this counter
 */
export type Flag = 'ok' | 'missing' | 'zero' | 'max64' | 'range';

export interface Segment {
  t0: number;
  t1: number;
  kw: number;
}

export interface Power {
  flags: Flag[];
  /** Step-after segments of accumulator power. Gaps between segments are deliberate (re-anchoring). */
  segments: Segment[];
}

const validValue = (v: number | null): v is number => v !== null && v > 0 && v < HUGE;

function valueFlag(v: number | null): Flag {
  if (v === null) return 'missing';
  if (v === 0) return 'zero';
  if (v > HUGE) return 'max64';
  return v > 0 ? 'ok' : 'range';
}

/**
 * Accumulator power, in kW, between good readings.
 *
 * In 'changes' mode, a segment runs from the reading where a value first appeared to the next reading with a
 * different value. This smooths the counters' hold-then-catch-up pattern. In 'pairwise' mode, a segment runs
 * between adjacent good readings.
 *
 * A step that falls by more than the slack, or rises faster than the limit, is out of range: the reading is
 * flagged and skipped, and the previous good reading carries forward. If the out-of-range reading starts a run
 * of readings that agree with each other (a reset or a jump), power re-anchors there instead, so one permanent
 * step doesn't flag the rest of the day.
 */
export function computePower(s: Series, limitKw: number, mode: PowerMode): Power {
  const n = s.t.length;
  const flags = s.acc.map(valueFlag);
  const segments: Segment[] = [];
  const good: number[] = [];
  for (let i = 0; i < n; i++) if (flags[i] === 'ok') good.push(i);
  if (good.length === 0) return { flags, segments };

  const plausible = (from: number, to: number) => {
    const de = s.acc[to]! - s.acc[from]!;
    const dh = (s.t[to] - s.t[from]) / H;
    return de >= -SLACK_KWH && de <= limitKw * dh + SLACK_KWH;
  };
  // A reset or jump: the next two good readings agree with the bad one.
  const startsRun = (g: number) =>
    g + 2 < good.length && plausible(good[g], good[g + 1]) && plausible(good[g + 1], good[g + 2]);

  // `a` is the anchor (last accepted reading). `first` is where the anchor's value first appeared.
  let a = good[0];
  let first = a;
  for (let g = 1; g < good.length; g++) {
    const i = good[g];
    // Rates are measured from when the value first appeared, as in the detector.
    if (!plausible(first, i) && !plausible(a, i)) {
      flags[i] = 'range';
      if (startsRun(g)) a = first = i;
      continue;
    }
    const de = s.acc[i]! - s.acc[a]!;
    if (mode === 'pairwise') {
      segments.push({ t0: s.t[a], t1: s.t[i], kw: (de / (s.t[i] - s.t[a])) * H });
      a = first = i;
    } else if (de !== 0) {
      segments.push({ t0: s.t[first], t1: s.t[i], kw: ((s.acc[i]! - s.acc[first]!) / (s.t[i] - s.t[first])) * H });
      a = first = i;
    } else {
      a = i;
    }
  }
  // A value still held at the end of the data: 0 kW since it appeared.
  if (mode === 'changes' && a !== first) segments.push({ t0: s.t[first], t1: s.t[a], kw: 0 });
  return { flags, segments };
}

/** The cleaned counter, as drawn: power segments, and kWh since the day's first cleaned value. */
export interface Cleaned {
  segments: Segment[];
  rel: (number | null)[];
  /** Flags the cleaner gave each reading (ok, filled_inst, interpolated, deleted, gap, ...). */
  flag: (string | null)[];
}

/** Flags whose cleaned value is an estimate rather than the reading. */
export const FILLED_FLAGS = new Set(['filled_inst', 'interpolated']);

/** The cleaned counter for the chart, or null when the system isn't in the cleaned dataset. */
export function computeCleaned(s: Series, mode: PowerMode): Cleaned | null {
  if (!s.clean || !s.flag) return null;
  // Cleaned values never fall, and a catch-up after an outage may be faster than the limit, so nothing is
  // flagged out of range here.
  const { segments } = computePower({ ...s, acc: s.clean }, Infinity, mode);
  let base: number | null = null;
  for (let i = 0; i < s.t.length; i++) {
    if (s.t[i] >= s.dayStart && s.clean[i] !== null) {
      base = s.clean[i];
      break;
    }
  }
  const rel = s.clean.map((v) => (v === null || base === null ? null : v - base));
  return { segments, rel, flag: s.flag };
}

/** Whether instantaneous power at reading i can be trusted. */
export function instValid(s: Series, i: number, limitKw: number): boolean {
  const p = s.inst[i];
  if (p === null || p < 0 || p > limitKw) return false;
  // A Modbus block read failure zeroes the counter and instantaneous power together.
  if (p === 0 && s.acc[i] === 0) return false;
  return true;
}

export interface Energy {
  /** Index of the reading both lines start from: the first good reading of the day. -1 if there is none. */
  base: number;
  /** Counter minus its base value (kWh), or null for a bad reading. */
  raw: (number | null)[];
  /** Integrated instantaneous power since the base reading (kWh), or null before it. */
  virtual: (number | null)[];
  /** Intervals [t0, t1] the virtual accumulator didn't integrate across. */
  gaps: [number, number][];
}

/** The energy view: the counter and the virtual accumulator, both as kWh since the day's first good reading. */
export function computeEnergy(s: Series, flags: Flag[], limitKw: number): Energy {
  const n = s.t.length;
  const raw: (number | null)[] = new Array(n).fill(null);
  const virtual: (number | null)[] = new Array(n).fill(null);
  const gaps: [number, number][] = [];
  let base = -1;
  for (let i = 0; i < n; i++) {
    if (s.t[i] >= s.dayStart && validValue(s.acc[i]) && flags[i] === 'ok') {
      base = i;
      break;
    }
  }
  if (base < 0) return { base, raw, virtual, gaps };

  const b = s.acc[base]!;
  for (let i = 0; i < n; i++) if (validValue(s.acc[i])) raw[i] = s.acc[i]! - b;

  let e = 0;
  virtual[base] = 0;
  for (let i = base + 1; i < n; i++) {
    const dt = s.t[i] - s.t[i - 1];
    if (dt <= MAX_GAP_MS && instValid(s, i - 1, limitKw) && instValid(s, i, limitKw)) {
      e += ((s.inst[i - 1]! + s.inst[i]!) / 2) * (dt / H);
    } else {
      gaps.push([s.t[i - 1], s.t[i]]);
    }
    virtual[i] = e;
  }
  return { base, raw, virtual, gaps };
}

/** Index of the reading nearest to time t (s.t is ascending). */
export function nearestIndex(t: number[], x: number): number {
  let lo = 0;
  let hi = t.length - 1;
  while (lo < hi) {
    const mid = (lo + hi) >> 1;
    if (t[mid] < x) lo = mid + 1;
    else hi = mid;
  }
  if (lo > 0 && Math.abs(t[lo - 1] - x) <= Math.abs(t[lo] - x)) return lo - 1;
  return lo;
}

/** The power segment covering time x, if any. */
export function segmentAt(segments: Segment[], x: number): Segment | undefined {
  let lo = 0;
  let hi = segments.length - 1;
  while (lo <= hi) {
    const mid = (lo + hi) >> 1;
    const sg = segments[mid];
    if (x < sg.t0) hi = mid - 1;
    else if (x >= sg.t1) lo = mid + 1;
    else return sg;
  }
  return undefined;
}

const nzDate = new Intl.DateTimeFormat('en-CA', { timeZone: 'Pacific/Auckland' });
const nzTime = new Intl.DateTimeFormat('en-NZ', {
  timeZone: 'Pacific/Auckland',
  hour: '2-digit',
  minute: '2-digit',
  second: '2-digit',
  hourCycle: 'h23',
});
const nzHM = new Intl.DateTimeFormat('en-NZ', {
  timeZone: 'Pacific/Auckland',
  hour: '2-digit',
  minute: '2-digit',
  hourCycle: 'h23',
});

/** NZ calendar day (YYYY-MM-DD) of an epoch-ms time. */
export const nzDay = (t: number) => nzDate.format(t);
export const fmtTime = (t: number) => nzTime.format(t);
export const fmtHM = (t: number) => nzHM.format(t);
export const fmtDateTime = (t: number) => `${nzDay(t)} ${fmtHM(t)}`;

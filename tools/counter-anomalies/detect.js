// Detects anomalies in Sunvolt lifetime energy counters for one system.
// See docs/energy-counter-anomalies-plan.md for the rules.

const FIELDS = ['pv', 'chg', 'dis', 'imp', 'exp'];
// Inverters are 100 or 200 kW. PV arrays are oversized 1.44x, so PV can reach 144 or 288 kW.
// Above the higher limit is definite; between the two is suspect (we don't know which rating a unit has).
const LIMITS = { pv: [144, 288], chg: [100, 200], dis: [100, 200], imp: [100, 200], exp: [100, 200] };
// Minimum slack (kWh). The slack grows to the counter's own resolution: a counter that shows whole kWh can tick up
// 1 kWh a few seconds after its last change, because its last shown value was truncated.
const SLACK = 0.25;
const HUGE = 1.8e17;
const H = 3600e3;
const LOOKAHEAD_MS = 7 * 24 * H;
const LOOKAHEAD_MAX = 200000; // readings; bounds the scan when a counter is bad for a long time

// Rates are measured over at least this long. Reading timestamps jitter against when the counter actually
// updates, so over a single 30 s step normal output can look like 2x the inverter rating.
const MIN_WINDOW_MS = 5 * 60e3;
const SUSTAIN_GAP_MS = H; // consecutive over-limit rises closer than this merge into one sustained event
const SUSTAIN_MIN = 3;     // ...when there are at least this many

const valid = x => x > 0 && x < HUGE;
const level = (durMs, n) => n === 1 ? 'single' : durMs <= H ? 'short' : 'long';

// Smallest step the counter normally moves by: the 5th percentile of positive steps, snapped to a power of ten.
function resolution(v, idx) {
  const steps = [];
  for (let a = 1; a < idx.length && steps.length < 200000; a++) { const d = v[idx[a]] - v[idx[a - 1]]; if (d > 1e-9) steps.push(d); }
  if (!steps.length) return 0;
  steps.sort((x, y) => x - y);
  const p5 = steps[Math.floor(steps.length * 0.05)];
  return Math.pow(10, Math.round(Math.log10(p5)));
}

// T: Float64Array of times (ms, ascending). V: one Float64Array per field (NaN where the field is missing).
// limitScale multiplies the rate limits, e.g. 2 for a system that reports the total of two inverters.
// Returns events with reading indexes (i0, i1) so callers can pull context, and each field's resolution.
function detect(T, V, limitScale = 1) {
  const events = [];
  const res = {};
  FIELDS.forEach((f, k) => {
    const v = V[k];
    const [suspectKw, definiteKw] = LIMITS[f].map(x => x * limitScale);
    // readings where this field is present; missing values neither start nor break a run
    const pres = [];
    for (let i = 0; i < T.length; i++) if (!Number.isNaN(v[i])) pres.push(i);

    // 1. zero and 64-bit-max runs (consecutive readings)
    let firstGood = -1;
    for (const i of pres) if (valid(v[i])) { firstGood = i; break; }
    for (let a = 0; a < pres.length;) {
      const i = pres[a];
      const kind = v[i] === 0 ? 'zero' : v[i] > HUGE ? 'max64' : null;
      if (!kind) { a++; continue; }
      let b = a;
      while (b + 1 < pres.length && (kind === 'zero' ? v[pres[b + 1]] === 0 : v[pres[b + 1]] > HUGE)) b++;
      const j = pres[b], n = b - a + 1;
      // a zero run before the counter first counts is commissioning, not a blip
      const leading = kind === 'zero' && (firstGood === -1 || j < firstGood);
      events.push({ f, cls: leading ? 'zero_leading' : kind, i0: i, i1: j, n, t0: T[i], t1: T[j], lvl: level(T[j] - T[i], n) });
      a = b + 1;
    }

    // 2. rate blips, resets and jumps over the valid readings only
    const idx = pres.filter(i => valid(v[i]));
    if (!idx.length) return;
    res[f] = resolution(v, idx);
    const slack = Math.max(SLACK, res[f] * 1.05);
    const rateEvents = [];
    // tL is when the trusted value L first appeared: counters often hold a value for several readings and then
    // catch up, so the allowed rise is measured from the last change, not the last reading.
    const ok = (L, tL, vi, ti) => vi >= L - slack && vi <= L + suspectKw * Math.max(ti - tL, MIN_WINDOW_MS) / H + slack;
    let L = v[idx[0]], tL = T[idx[0]];
    const accept = i => { if (v[i] !== L) { L = v[i]; tL = T[i]; } };
    for (let a = 1; a < idx.length;) {
      const i = idx[a];
      if (ok(L, tL, v[i], T[i])) { accept(i); a++; continue; }
      const kw = (v[i] - L) / (Math.max(T[i] - tL, MIN_WINDOW_MS) / H);
      const grade = v[i] < L - slack || Math.abs(kw) > definiteKw ? 'definite' : 'suspect';
      // a return must be plausible from L and also move back from the bad value (down after a rise, up after a fall)
      const back = j => v[i] > L ? v[j] < v[i] - slack : v[j] > v[i] + slack;
      let b = a + 1;
      const bMax = Math.min(idx.length, a + LOOKAHEAD_MAX);
      while (b < bMax && T[idx[b]] - T[i] <= LOOKAHEAD_MS && !(ok(L, tL, v[idx[b]], T[idx[b]]) && back(idx[b]))) b++;
      if (b < bMax && T[idx[b]] - T[i] <= LOOKAHEAD_MS) {
        const n = b - a, last = idx[b - 1];
        let peak = 0;
        for (let c = a; c < b; c++) { const d = v[idx[c]] - L; if (Math.abs(d) > Math.abs(peak)) peak = d; }
        rateEvents.push({ f, cls: 'blip', dir: peak > 0 ? 'up' : 'down', grade, i0: i, i1: last, n,
          t0: T[i], t1: T[last], tRet: T[idx[b]], lvl: level(T[idx[b]] - T[i], n), kwh: peak, kw, base: L });
        a = b; // the returning reading is checked as normal
      } else {
        rateEvents.push({ f, cls: v[i] < L ? 'reset' : 'jump', grade, i0: i, i1: i, n: 1, t0: T[i], t1: T[i],
          kwh: v[i] - L, kw, base: L });
        accept(i); a++;
      }
    }
    events.push(...mergeSustained(rateEvents));
  });
  return { events, res };
}

// Runs of over-limit rises that never come back are the counter genuinely moving fast (high output, or a rating
// above our limits), not a fault. Merge them into one 'sustained' event so they don't swamp real jumps.
function mergeSustained(evs) {
  const out = [];
  for (let a = 0; a < evs.length;) {
    if (evs[a].cls !== 'jump') { out.push(evs[a]); a++; continue; }
    let b = a;
    while (b + 1 < evs.length && evs[b + 1].cls === 'jump' && evs[b + 1].t0 - evs[b].t1 <= SUSTAIN_GAP_MS) b++;
    const run = evs.slice(a, b + 1);
    if (run.length >= SUSTAIN_MIN) {
      const top = run.reduce((m, e) => Math.abs(e.kw) > Math.abs(m.kw) ? e : m);
      out.push({ f: run[0].f, cls: 'sustained', grade: run.some(e => e.grade === 'definite') ? 'definite' : 'suspect',
        i0: run[0].i0, i1: run[run.length - 1].i1, n: run.length, t0: run[0].t0, t1: run[run.length - 1].t1,
        kwh: run.reduce((s, e) => s + e.kwh, 0), kw: top.kw, base: run[0].base, peakI: top.i0 });
    } else out.push(...run);
    a = b + 1;
  }
  return out;
}

// Last valid value per bucket (ms), per field.
function overview(T, V, bucketMs) {
  return V.map(v => {
    const pts = [];
    let cur = -1, last = null, lastT = 0;
    for (let i = 0; i < T.length; i++) {
      if (!valid(v[i])) continue;
      const b = Math.floor(T[i] / bucketMs);
      if (b !== cur && last !== null) pts.push([lastT, last]);
      cur = b; last = v[i]; lastT = T[i];
    }
    if (last !== null) pts.push([lastT, last]);
    return pts;
  });
}

module.exports = { FIELDS, LIMITS, SLACK, HUGE, detect, overview };

// Runs the counter anomaly detector over every system and writes one JSON file for the report page.
//
// Usage: node run.js <parts-dir> <systems.json> <out.json>
//   parts-dir     DuckDB CSV export partitioned by battery_id (see README.md)
//   systems.json  [{battery_id, name, date_created}] from the system table
const fs = require('fs');
const path = require('path');
const { FIELDS, LIMITS, SLACK, HUGE, detect, overview } = require('./detect');

const [, , partsDir, systemsFile, outFile] = process.argv;
const DAY = 86400e3, CTX = 15, CTX_LONG = 60;
const systems = JSON.parse(fs.readFileSync(systemsFile, 'utf8'));
const byId = new Map(systems.map(s => [s.battery_id, s]));
// Systems that report the total of two inverters (their PV equals the sum of the -1/-2 units), so limits double.
const SITE_TOTALS = new Set(['Kaiwaiwai-Farms', 'Martinborough-P-and-K', 'NZGB-Hastings', 'Trinity Holdings Ltd', 'VN_KM-Thomas']);

function load(dir) {
  const files = fs.readdirSync(dir).filter(f => f.endsWith('.csv'));
  const rows = [];
  for (const f of files) {
    for (const l of fs.readFileSync(path.join(dir, f), 'utf8').split('\n')) {
      if (!l) continue;
      const p = l.split(',');
      rows.push([+p[0], ...p.slice(1, 6).map(x => x === '' ? NaN : +x)]);
    }
  }
  rows.sort((a, b) => a[0] - b[0]);
  const T = new Float64Array(rows.length), V = FIELDS.map(() => new Float64Array(rows.length));
  rows.forEach((r, i) => { T[i] = r[0]; FIELDS.forEach((_, k) => { V[k][i] = r[k + 1]; }); });
  return { T, V };
}

const r3 = x => Math.round(x * 1000) / 1000;
const CLS = ['zero', 'max64', 'blip', 'reset', 'jump', 'zero_leading', 'sustained'];
const LVL = ['single', 'short', 'long'];
const out = [];
for (const d of fs.readdirSync(partsDir).sort()) {
  const id = d.replace(/^battery_id=/, '');
  const { T, V } = load(path.join(partsDir, d));
  const N = T.length;
  const s = byId.get(id) || {};
  const scale = SITE_TOTALS.has(s.name) ? 2 : 1;
  const { events, res } = detect(T, V, scale);
  const t0 = T[0];
  const val = (k, i) => { const x = V[k][i]; return Number.isNaN(x) ? null : x > HUGE ? 'max' : r3(x); };
  // context only for rate events and permanent changes: zero/max runs are fully described by their span
  const ctx = e => {
    const k = FIELDS.indexOf(e.f), o = [];
    // a sustained run can last days: show the readings around its steepest step instead
    if (e.cls === 'sustained') e = Object.assign({}, e, { i0: e.peakI, i1: e.peakI });
    const lo = Math.max(0, e.i0 - CTX), hi = Math.min(N - 1, e.i1 + CTX);
    const push = i => o.push([Math.round((T[i] - t0) / 1000), val(k, i)]);
    if (e.i1 - e.i0 <= 2 * CTX_LONG) for (let i = lo; i <= hi; i++) push(i);
    else { for (let i = lo; i < e.i0 + CTX_LONG; i++) push(i); o.push(null); for (let i = e.i1 - CTX_LONG + 1; i <= hi; i++) push(i); }
    return o;
  };
  // daily overview, stored as offsets in seconds from t0
  const ov = overview(T, V, DAY).map(p => p.map(([t, x]) => [Math.round((t - t0) / 1000), r3(x)]));
  out.push({
    id, name: s.name || null, created: s.date_created ? Date.parse(s.date_created) : null,
    t0, last: T[N - 1], readings: N, scale, res: FIELDS.map(f => res[f] ?? null),
    present: FIELDS.map((_, k) => { let n = 0; for (let i = 0; i < N; i++) if (!Number.isNaN(V[k][i])) n++; return n; }),
    ov,
    // [field, cls, lvl, grade(1=definite), dir(1=up), t0 s, end s, n, kwh, kw, base, ctx]
    ev: events.map(e => {
      const rate = e.cls === 'blip' || e.cls === 'reset' || e.cls === 'jump' || e.cls === 'sustained';
      const a = [FIELDS.indexOf(e.f), CLS.indexOf(e.cls), LVL.indexOf(e.lvl), e.grade === 'definite' ? 1 : 0, e.dir === 'up' ? 1 : 0,
        Math.round((e.t0 - t0) / 1000), Math.round(((e.tRet || e.t1) - t0) / 1000), e.n];
      if (rate) a.push(r3(e.kwh), Math.round(e.kw), r3(e.base), ctx(e));
      return a;
    }),
  });
  const c = {}; events.forEach(e => { c[e.cls] = (c[e.cls] || 0) + 1; });
  console.error(`${(s.name || id).padEnd(34)} ${String(N).padStart(8)} readings  ${JSON.stringify(c)}`);
}
fs.writeFileSync(outFile, JSON.stringify({
  generated: new Date().toISOString(), fields: FIELDS, limits: LIMITS, slack_kwh: SLACK, cls: CLS, lvl: LVL, systems: out,
}));

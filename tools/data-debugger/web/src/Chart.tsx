// The daily chart: power (kW) or energy (kWh) for one metric over one NZ day, with bad readings, anomaly bands,
// hover and drag-to-zoom. Hand-drawn SVG with d3 scales.

import { useMemo, useRef, useState } from 'react';
import { scaleLinear } from 'd3';
import { Box, Paper, Text } from '@mantine/core';
import { useElementSize } from '@mantine/hooks';
import type { Anomaly, Series } from './api';
import {
  type Cleaned,
  type Energy,
  FILLED_FLAGS,
  type Power,
  fmtHM,
  fmtTime,
  instValid,
  MAX_GAP_MS,
  nearestIndex,
  segmentAt,
} from './series';
import { anomalyColor, anomalyLabel, C } from './style';

export type View = 'power' | 'energy';

interface Props {
  series: Series;
  power: Power;
  energy: Energy;
  view: View;
  showInst: boolean;
  /** The cleaned counter, or null when the system isn't in the cleaned dataset. */
  cleaned: Cleaned | null;
  showClean: boolean;
  limitKw: number;
  anomalies: Anomaly[];
  highlight: Anomaly | null;
  zoom: [number, number] | null;
  onZoom: (z: [number, number] | null) => void;
}

const HEIGHT = 440;
const M = { l: 60, r: 16, t: 14, b: 30 };
const MIN_BAND_PX = 4;
const MIN_TICK_SPACING_PX = 4;

export function Chart(props: Props) {
  const { ref, width } = useElementSize();
  return (
    <Box ref={ref} pos="relative" h={HEIGHT}>
      {width > 0 && <Plot {...props} width={width} />}
    </Box>
  );
}

function Plot({
  series: s,
  power,
  energy,
  view,
  showInst,
  cleaned,
  showClean,
  limitKw,
  anomalies,
  highlight,
  zoom,
  onZoom,
  width,
}: Props & { width: number }) {
  const clean = showClean ? cleaned : null;
  const iw = width - M.l - M.r;
  const ih = HEIGHT - M.t - M.b;
  const [domainStart, domainEnd] = zoom ?? [s.dayStart, s.dayEnd];
  const x = scaleLinear().domain([domainStart, domainEnd]).range([0, iw]);

  const visible = (i: number) => s.t[i] >= domainStart && s.t[i] <= domainEnd;

  // y domain. Power: 0 to the limit. Energy: fitted to good readings and the virtual line in view, so one blip
  // can't flatten the day.
  const yDomain = useMemo<[number, number]>(() => {
    if (view === 'power') return [0, limitKw];
    let lo = 0;
    let hi = 0;
    for (let i = 0; i < s.t.length; i++) {
      if (!visible(i)) continue;
      const r = energy.raw[i];
      if (r !== null && power.flags[i] === 'ok') {
        lo = Math.min(lo, r);
        hi = Math.max(hi, r);
      }
      const v = energy.virtual[i];
      if (showInst && v !== null) {
        lo = Math.min(lo, v);
        hi = Math.max(hi, v);
      }
      const c = clean?.rel[i] ?? null;
      if (c !== null) {
        lo = Math.min(lo, c);
        hi = Math.max(hi, c);
      }
    }
    if (hi - lo < 1) hi = lo + 1;
    const pad = (hi - lo) * 0.05;
    return [lo === 0 ? 0 : lo - pad, hi + pad];
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [view, limitKw, s, energy, power, showInst, clean, domainStart, domainEnd]);
  const y = scaleLinear().domain(yDomain).range([ih, 0]);
  const yClamp = (v: number) => y(Math.max(yDomain[0], Math.min(yDomain[1], v)));

  const paths = useMemo(() => {
    const out = { main: '', ticks: '', inst: '', virtual: '', clean: '' };
    const n = s.t.length;
    // Sample ticks only once samples are far enough apart to tell apart.
    let inView = 0;
    for (let i = 0; i < n; i++) if (visible(i)) inView++;
    const showTicks = inView > 0 && iw / inView >= MIN_TICK_SPACING_PX;
    if (view === 'power') {
      let prevT1 = NaN;
      for (const sg of power.segments) {
        if (sg.t1 < domainStart || sg.t0 > domainEnd) {
          prevT1 = NaN;
          continue;
        }
        const yy = yClamp(sg.kw);
        out.main +=
          sg.t0 === prevT1
            ? `V${yy.toFixed(1)}H${x(sg.t1).toFixed(1)}`
            : `M${x(sg.t0).toFixed(1)},${yy.toFixed(1)}H${x(sg.t1).toFixed(1)}`;
        prevT1 = sg.t1;
      }
      for (let i = 0; i < n; i++) {
        if (!showTicks || power.flags[i] !== 'ok' || !visible(i)) continue;
        const sg = segmentAt(power.segments, s.t[i]) ?? segmentAt(power.segments, s.t[i] - 1);
        if (!sg) continue;
        const xx = x(s.t[i]).toFixed(1);
        const yy = yClamp(sg.kw);
        out.ticks += `M${xx},${(yy - 4).toFixed(1)}V${(yy + 4).toFixed(1)}`;
      }
      // Instantaneous power is a point sample, so it's joined linearly: a step would shift it by an interval
      // against the counter power. It breaks at bad samples and at gaps longer than MAX_GAP_MS.
      if (showInst) {
        let open = false;
        for (let i = 0; i < n; i++) {
          if (!instValid(s, i, limitKw) || (open && s.t[i] - s.t[i - 1] > MAX_GAP_MS)) {
            open = false;
            if (!instValid(s, i, limitKw)) continue;
          }
          const pt = `${x(s.t[i]).toFixed(1)},${yClamp(s.inst[i]!).toFixed(1)}`;
          out.inst += open ? `L${pt}` : `M${pt}`;
          open = true;
        }
      }
      if (clean) {
        let prev = NaN;
        for (const sg of clean.segments) {
          if (sg.t1 < domainStart || sg.t0 > domainEnd) {
            prev = NaN;
            continue;
          }
          const yy = yClamp(sg.kw).toFixed(1);
          out.clean += sg.t0 === prev ? `V${yy}H${x(sg.t1).toFixed(1)}` : `M${x(sg.t0).toFixed(1)},${yy}H${x(sg.t1).toFixed(1)}`;
          prev = sg.t1;
        }
      }
    } else {
      if (clean) {
        let open = false;
        for (let i = 0; i < n; i++) {
          const c = clean.rel[i];
          if (c === null) {
            // a gap in the cleaned data breaks the line
            if (clean.flag[i] === 'gap') open = false;
            continue;
          }
          const xx = x(s.t[i]).toFixed(1);
          const yy = yClamp(c).toFixed(1);
          out.clean += open ? `H${xx}V${yy}` : `M${xx},${yy}`;
          open = true;
        }
      }
      let open = false;
      for (let i = 0; i < n; i++) {
        const r = energy.raw[i];
        if (r === null || power.flags[i] !== 'ok') continue;
        const xx = x(s.t[i]).toFixed(1);
        const yy = yClamp(r).toFixed(1);
        out.main += open ? `H${xx}V${yy}` : `M${xx},${yy}`;
        if (showTicks) out.ticks += `M${xx},${(+yy - 3).toFixed(1)}V${(+yy + 3).toFixed(1)}`;
        open = true;
      }
      if (showInst) {
        const gapEnds = new Set(energy.gaps.map((g) => g[1]));
        let vOpen = false;
        for (let i = 0; i < n; i++) {
          const v = energy.virtual[i];
          if (v === null) continue;
          const pt = `${x(s.t[i]).toFixed(1)},${yClamp(v).toFixed(1)}`;
          // Across a gap the virtual accumulator is flat: draw it dashed by leaving it out of the line.
          out.virtual += vOpen && !gapEnds.has(s.t[i]) ? `L${pt}` : `M${pt}`;
          vOpen = true;
        }
      }
    }
    return out;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [s, power, energy, view, showInst, clean, limitKw, domainStart, domainEnd, iw, yDomain[0], yDomain[1]]);

  // Bad readings: zero and max64 on the x axis; out-of-range steps on the x axis in power view, and at their
  // (clamped) value in energy view.
  const marks = useMemo(() => {
    const out: { x: number; y: number; color: string; key: number }[] = [];
    for (let i = 0; i < s.t.length; i++) {
      const f = power.flags[i];
      if (f === 'ok' || f === 'missing' || !visible(i)) continue;
      const color = f === 'zero' ? C.zero : C.range;
      const yy = view === 'energy' && f === 'range' && energy.raw[i] !== null ? yClamp(energy.raw[i]!) : ih;
      out.push({ x: x(s.t[i]), y: yy, color, key: i });
    }
    return out;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [s, power, energy, view, domainStart, domainEnd, iw, yDomain[0], yDomain[1]]);

  // Readings the cleaner filled (an estimate, not the reading): hollow squares on the cleaned line.
  const filled = useMemo(() => {
    if (!clean || view !== 'energy') return [];
    const out: { x: number; y: number; key: number }[] = [];
    for (let i = 0; i < s.t.length; i++) {
      const c = clean.rel[i];
      if (c === null || !visible(i) || !FILLED_FLAGS.has(clean.flag[i] ?? '')) continue;
      out.push({ x: x(s.t[i]), y: yClamp(c), key: i });
    }
    return out;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [s, clean, view, domainStart, domainEnd, iw, yDomain[0], yDomain[1]]);

  // Instantaneous power above the limit: a marker on the top edge.
  const instOver = useMemo(() => {
    if (view !== 'power' || !showInst) return [];
    const out: number[] = [];
    for (let i = 0; i < s.t.length; i++) if (visible(i) && (s.inst[i] ?? 0) > limitKw) out.push(x(s.t[i]));
    return out;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [s, view, showInst, limitKw, domainStart, domainEnd, iw]);

  const bands = anomalies
    .filter((a) => a.end >= domainStart && a.start <= domainEnd)
    .map((a, k) => {
      const x0 = x(Math.max(a.start, domainStart));
      const x1 = x(Math.min(a.end, domainEnd));
      const w = Math.max(x1 - x0, MIN_BAND_PX);
      const isHi = highlight !== null && a.start === highlight.start && a.class === highlight.class;
      return (
        <rect
          key={k}
          x={x0 - (w - (x1 - x0)) / 2}
          y={0}
          width={w}
          height={ih}
          fill={anomalyColor(a.class)}
          fillOpacity={isHi ? 0.4 : 0.18}
          stroke={isHi ? anomalyColor(a.class) : 'none'}
        />
      );
    });

  // Ticks: every `step` minutes from local midnight, chosen for about one label per 90 px.
  const xTicks = useMemo(() => {
    const spanMin = (domainEnd - domainStart) / 60e3;
    const steps = [1, 2, 5, 10, 15, 30, 60, 120, 180, 360];
    const step = steps.find((st) => spanMin / st <= iw / 90) ?? 360;
    const stepMs = step * 60e3;
    const ticks: number[] = [];
    const first = s.dayStart + Math.ceil((domainStart - s.dayStart) / stepMs) * stepMs;
    for (let t = first; t <= domainEnd; t += stepMs) ticks.push(t);
    return ticks;
  }, [s.dayStart, domainStart, domainEnd, iw]);
  const yTicks = y.ticks(6);

  // Hover and drag-to-zoom.
  const [hoverX, setHoverX] = useState<number | null>(null);
  const [drag, setDrag] = useState<[number, number] | null>(null);
  const dragging = useRef(false);
  const localX = (e: React.MouseEvent) => {
    const rect = (e.currentTarget as SVGRectElement).getBoundingClientRect();
    return Math.max(0, Math.min(iw, e.clientX - rect.left));
  };

  const hoverIdx = hoverX === null || s.t.length === 0 ? -1 : nearestIndex(s.t, x.invert(hoverX));
  const hoverT = hoverIdx >= 0 ? s.t[hoverIdx] : null;

  return (
    <>
      <svg width={width} height={HEIGHT} style={{ display: 'block', userSelect: 'none' }}>
        <defs>
          <clipPath id="plot">
            <rect width={iw} height={ih} />
          </clipPath>
        </defs>
        <g transform={`translate(${M.l},${M.t})`}>
          {yTicks.map((v) => (
            <g key={v} transform={`translate(0,${y(v)})`}>
              <line x2={iw} stroke={C.grid} />
              <text x={-8} dy="0.32em" textAnchor="end" fontSize={11} fill={C.axis}>
                {v}
              </text>
            </g>
          ))}
          <text transform={`translate(${-46},${ih / 2}) rotate(-90)`} textAnchor="middle" fontSize={11} fill={C.axis}>
            {view === 'power' ? 'kW' : 'kWh since midnight'}
          </text>
          {xTicks.map((t) => (
            <g key={t} transform={`translate(${x(t)},${ih})`}>
              <line y1={-ih} y2={0} stroke={C.grid} />
              <text y={18} textAnchor="middle" fontSize={11} fill={C.axis}>
                {fmtHM(t)}
              </text>
            </g>
          ))}
          <g clipPath="url(#plot)">
            {bands}
            {view === 'power' && (
              <line x1={0} x2={iw} y1={y(limitKw)} y2={y(limitKw)} stroke={C.range} strokeDasharray="4 4" strokeOpacity={0.6} />
            )}
            {paths.inst && <path d={paths.inst} fill="none" stroke={C.inst} strokeWidth={1.5} strokeOpacity={0.9} />}
            {paths.virtual && <path d={paths.virtual} fill="none" stroke={C.inst} strokeWidth={1.75} />}
            <path d={paths.main} fill="none" stroke={C.acc} strokeWidth={1.75} />
            {paths.clean && <path d={paths.clean} fill="none" stroke={C.clean} strokeWidth={2} strokeDasharray="6 3" />}
            {filled.map((f) => (
              <rect key={f.key} x={f.x - 3} y={f.y - 3} width={6} height={6} fill={C.bg} stroke={C.clean} strokeWidth={1.5} />
            ))}
            <path d={paths.ticks} fill="none" stroke={C.acc} strokeWidth={1} strokeOpacity={0.55} />
            {instOver.map((xx, k) => (
              <path key={k} d={`M${xx - 4},0L${xx + 4},0L${xx},7Z`} fill={C.inst} />
            ))}
            {marks.map((m) => (
              <circle key={m.key} cx={m.x} cy={m.y} r={3.5} fill={m.color} stroke={C.bg} strokeWidth={1} />
            ))}
            {hoverT !== null && <line x1={x(hoverT)} x2={x(hoverT)} y2={ih} stroke={C.axis} strokeOpacity={0.6} />}
            {drag && (
              <rect
                x={Math.min(drag[0], drag[1])}
                width={Math.abs(drag[1] - drag[0])}
                height={ih}
                fill={C.acc}
                fillOpacity={0.12}
              />
            )}
          </g>
          <line y1={ih} y2={ih} x2={iw} stroke={C.axis} />
          <rect
            width={iw}
            height={ih}
            fill="transparent"
            style={{ cursor: 'crosshair' }}
            onMouseMove={(e) => {
              const lx = localX(e);
              setHoverX(lx);
              if (dragging.current) setDrag((d) => (d ? [d[0], lx] : d));
            }}
            onMouseLeave={() => {
              setHoverX(null);
              dragging.current = false;
              setDrag(null);
            }}
            onMouseDown={(e) => {
              dragging.current = true;
              const lx = localX(e);
              setDrag([lx, lx]);
            }}
            onMouseUp={() => {
              dragging.current = false;
              if (drag && Math.abs(drag[1] - drag[0]) > 5) {
                const a = x.invert(Math.min(drag[0], drag[1]));
                const b = x.invert(Math.max(drag[0], drag[1]));
                onZoom([a, b]);
              }
              setDrag(null);
            }}
            onDoubleClick={() => onZoom(null)}
          />
        </g>
      </svg>
      {hoverIdx >= 0 && hoverX !== null && (
        <Tooltip
          s={s}
          i={hoverIdx}
          power={power}
          energy={energy}
          view={view}
          limitKw={limitKw}
          clean={clean}
          anomalies={anomalies}
          left={M.l + hoverX}
          flip={hoverX > iw - 260}
        />
      )}
    </>
  );
}

function Tooltip({
  s,
  i,
  power,
  energy,
  view,
  limitKw,
  clean,
  anomalies,
  left,
  flip,
}: {
  s: Series;
  i: number;
  power: Power;
  energy: Energy;
  view: View;
  limitKw: number;
  clean: Cleaned | null;
  anomalies: Anomaly[];
  left: number;
  flip: boolean;
}) {
  const t = s.t[i];
  const acc = s.acc[i];
  const flag = power.flags[i];
  const sg = segmentAt(power.segments, t) ?? segmentAt(power.segments, t - 1);
  const inst = s.inst[i];
  const covering = anomalies.filter((a) => a.start <= t && a.end >= t);
  const row = (k: string, v: React.ReactNode, color?: string) => (
    <Text size="xs" key={k}>
      <Text span c="dimmed" size="xs">
        {k}{' '}
      </Text>
      <Text span size="xs" c={color} fw={500}>
        {v}
      </Text>
    </Text>
  );
  const raw = energy.raw[i];
  const virt = energy.virtual[i];
  return (
    <Paper
      shadow="md"
      p="xs"
      withBorder
      style={{
        position: 'absolute',
        top: M.t + 4,
        left: flip ? undefined : left + 12,
        right: flip ? `calc(100% - ${left - 12}px)` : undefined,
        pointerEvents: 'none',
        minWidth: 220,
        zIndex: 5,
      }}
    >
      <Text size="xs" fw={600}>
        {fmtTime(t)}
        {t < s.dayStart || t >= s.dayEnd ? ' (adjacent day)' : ''}
      </Text>
      {row('Counter', acc === null ? '—' : `${acc.toLocaleString(undefined, { maximumFractionDigits: 3 })} kWh`)}
      {flag !== 'ok' && row('Flag', flagLabel[flag], flag === 'zero' ? C.zero : C.range)}
      {view === 'power' && row('Counter power', sg ? `${sg.kw.toFixed(1)} kW` : '—', C.acc)}
      {clean && s.clean && (() => {
        const cv = s.clean[i];
        const cf = clean.flag[i];
        const csg = view === 'power' ? (segmentAt(clean.segments, t) ?? segmentAt(clean.segments, t - 1)) : undefined;
        const value =
          cv === null
            ? 'none'
            : view === 'power'
              ? `${csg ? csg.kw.toFixed(1) + ' kW' : '—'} (${cv.toLocaleString(undefined, { maximumFractionDigits: 3 })} kWh)`
              : `${cv.toLocaleString(undefined, { maximumFractionDigits: 3 })} kWh`;
        return row('Cleaned', `${value}${cf && cf !== 'ok' ? ` · ${cf.replace('_', ' ')}` : ''}`, C.clean);
      })()}
      {row(
        'Instantaneous',
        inst === null ? '—' : `${inst.toFixed(1)} kW${instValid(s, i, limitKw) ? '' : ' (ignored)'}`,
        C.inst,
      )}
      {view === 'energy' && (
        <>
          {row('Counter since midnight', raw === null ? '—' : `${raw.toFixed(2)} kWh`, C.acc)}
          {row('Virtual', virt === null ? '—' : `${virt.toFixed(2)} kWh`, C.inst)}
          {raw !== null && virt !== null && row('Difference', `${(raw - virt).toFixed(2)} kWh`)}
        </>
      )}
      {covering.map((a, k) => row(k === 0 ? 'In' : '', anomalyLabel(a), anomalyColor(a.class)))}
    </Paper>
  );
}

const flagLabel: Record<string, string> = {
  zero: 'zero reading',
  max64: '64-bit max reading',
  range: 'out of range (skipped)',
  missing: 'missing',
};

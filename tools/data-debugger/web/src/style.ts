import type { Anomaly, AnomalyClass } from './api';

/** Chart colours. Mantine's CSS variables follow the light/dark colour scheme. */
export const C = {
  acc: 'var(--mantine-color-blue-6)',
  inst: 'var(--mantine-color-grape-5)',
  clean: 'var(--mantine-color-teal-6)',
  zero: 'var(--mantine-color-red-6)',
  range: 'var(--mantine-color-orange-6)',
  grid: 'var(--mantine-color-default-border)',
  axis: 'var(--mantine-color-dimmed)',
  bg: 'var(--mantine-color-body)',
};

/** Mantine colour name and shade per anomaly class. */
export const classColor: Record<AnomalyClass, [string, number]> = {
  blip: ['yellow', 5],
  reset: ['red', 5],
  jump: ['pink', 5],
  out_of_sync: ['grape', 4],
  zero: ['gray', 5],
  max64: ['orange', 4],
  zero_leading: ['gray', 3],
};

export const anomalyColor = (c: AnomalyClass) => {
  const [name, shade] = classColor[c] ?? ['gray', 5];
  return `var(--mantine-color-${name}-${shade})`;
};

export const classLabel: Record<AnomalyClass, string> = {
  blip: 'Blip',
  reset: 'Reset',
  jump: 'Jump',
  out_of_sync: 'Out of sync',
  zero: 'Zero run',
  max64: '64-bit max run',
  zero_leading: 'Not counting yet',
};

export function anomalyLabel(a: Anomaly): string {
  const parts = [classLabel[a.class] ?? a.class];
  if (a.level) parts.push(a.level);
  if (a.magnitudeKwh !== null && a.class !== 'zero' && a.class !== 'zero_leading' && a.class !== 'max64')
    parts.push(`${a.magnitudeKwh > 0 ? '+' : ''}${a.magnitudeKwh.toFixed(1)} kWh`);
  return parts.join(' · ');
}

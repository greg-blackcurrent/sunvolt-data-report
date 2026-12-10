// The selected system's anomalies, filterable by metric and class and sortable by any column. Clicking a row
// jumps the chart to it.

import { useMemo, useState } from 'react';
import { Badge, Chip, Group, ScrollArea, Select, Table, Text, UnstyledButton } from '@mantine/core';
import type { Anomaly, AnomalyClass, Metric, MetricKey } from './api';
import { fmtDateTime, fmtTime, nzDay } from './series';
import { classColor, classLabel } from './style';

const CLASSES: AnomalyClass[] = ['blip', 'reset', 'jump', 'out_of_sync', 'zero', 'max64', 'zero_leading'];
// Zero runs are off by default: there are thousands, and they'd bury the rest. Their chip still shows the count.
const DEFAULT_CLASSES: AnomalyClass[] = ['blip', 'reset', 'jump', 'out_of_sync', 'max64'];

interface Props {
  anomalies: Anomaly[];
  metrics: Metric[];
  metric: MetricKey;
  selected: Anomaly | null;
  onSelect: (a: Anomaly) => void;
}

type SortKey = 'start' | 'end' | 'duration' | 'metric' | 'class' | 'level' | 'detectedBy' | 'readings' | 'kwh';

interface Column {
  key: SortKey;
  label: string;
  numeric?: boolean;
  title?: string;
  /** The value sorted on; null sorts last in either direction. */
  value: (a: Anomaly) => string | number | null;
}

const COLUMNS: Column[] = [
  { key: 'start', label: 'Start', value: (a) => a.start },
  { key: 'end', label: 'End', value: (a) => (a.end === a.start ? null : a.end) },
  { key: 'duration', label: 'Duration', numeric: true, value: (a) => (a.end > a.start ? a.end - a.start : null) },
  { key: 'metric', label: 'Metric', value: (a) => a.metric },
  { key: 'class', label: 'Class', value: (a) => classLabel[a.class] ?? a.class },
  { key: 'level', label: 'Level', value: (a) => a.level },
  { key: 'detectedBy', label: 'Detected by', value: (a) => a.detectedBy },
  { key: 'readings', label: 'Readings', numeric: true, value: (a) => a.readings },
  {
    key: 'kwh',
    label: 'kWh',
    numeric: true,
    title: 'Sorted by size, ignoring sign',
    value: (a) => (a.magnitudeKwh === null ? null : Math.abs(a.magnitudeKwh)),
  },
];

function compare(x: string | number | null, y: string | number | null): number {
  if (typeof x === 'number' && typeof y === 'number') return x - y;
  return String(x).localeCompare(String(y));
}

function duration(ms: number): string {
  if (ms < 60e3) return `${Math.round(ms / 1e3)} s`;
  if (ms < 3600e3) return `${Math.round(ms / 60e3)} min`;
  if (ms < 86400e3) return `${(ms / 3600e3).toFixed(1)} h`;
  return `${(ms / 86400e3).toFixed(1)} d`;
}

export function AnomalyTable({ anomalies, metrics, metric, selected, onSelect }: Props) {
  // 'current' follows the chart's metric.
  const [metricFilter, setMetricFilter] = useState<string>('current');
  const [classes, setClasses] = useState<string[]>(DEFAULT_CLASSES);
  const [sort, setSort] = useState<{ key: SortKey; desc: boolean }>({ key: 'start', desc: false });

  const counts = useMemo(() => {
    const c: Record<string, number> = {};
    for (const a of anomalies) {
      if (metricFilter === 'current' ? a.metric !== metric : metricFilter !== 'all' && a.metric !== metricFilter)
        continue;
      c[a.class] = (c[a.class] ?? 0) + 1;
    }
    return c;
  }, [anomalies, metricFilter, metric]);

  const rows = useMemo(() => {
    const filtered = anomalies.filter(
      (a) =>
        classes.includes(a.class) &&
        (metricFilter === 'all' || a.metric === (metricFilter === 'current' ? metric : metricFilter)),
    );
    const col = COLUMNS.find((c) => c.key === sort.key)!;
    const dir = sort.desc ? -1 : 1;
    return filtered.sort((a, b) => {
      const x = col.value(a);
      const y = col.value(b);
      if (x === null || y === null) {
        if (x !== y) return x === null ? 1 : -1;
      } else {
        const c = compare(x, y);
        if (c !== 0) return c * dir;
      }
      return a.start - b.start;
    });
  }, [anomalies, classes, metricFilter, metric, sort]);

  // A new column sorts ascending, except numbers, which start with the largest. Clicking again reverses it.
  const sortBy = (c: Column) =>
    setSort((s) => (s.key === c.key ? { key: c.key, desc: !s.desc } : { key: c.key, desc: !!c.numeric }));
  const label = (k: string) => metrics.find((m) => m.key === k)?.label ?? k;

  return (
    <>
      <Group gap="md" mb="xs" wrap="wrap">
        <Select
          size="xs"
          w={170}
          value={metricFilter}
          onChange={(v) => setMetricFilter(v ?? 'current')}
          data={[
            { value: 'current', label: `Chart metric (${label(metric)})` },
            { value: 'all', label: 'All metrics' },
            ...metrics.map((m) => ({ value: m.key, label: m.label })),
          ]}
          allowDeselect={false}
        />
        <Chip.Group multiple value={classes} onChange={setClasses}>
          <Group gap={6}>
            {CLASSES.map((c) => (
              <Chip key={c} value={c} size="xs" variant="outline">
                {classLabel[c]} ({counts[c] ?? 0})
              </Chip>
            ))}
          </Group>
        </Chip.Group>
      </Group>
      <ScrollArea.Autosize mah={360}>
        <Table highlightOnHover stickyHeader fz="xs" verticalSpacing={4}>
          <Table.Thead>
            <Table.Tr>
              {COLUMNS.map((c) => {
                const active = sort.key === c.key;
                return (
                  <Table.Th
                    key={c.key}
                    ta={c.key === 'readings' || c.key === 'kwh' ? 'right' : undefined}
                    aria-sort={active ? (sort.desc ? 'descending' : 'ascending') : 'none'}
                    title={c.title}
                  >
                    <UnstyledButton onClick={() => sortBy(c)} fz="xs" fw={700}>
                      {c.label}
                      <Text span c={active ? undefined : 'dimmed'} fz={10} ml={4}>
                        {active ? (sort.desc ? '▼' : '▲') : '↕'}
                      </Text>
                    </UnstyledButton>
                  </Table.Th>
                );
              })}
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {rows.slice(0, 2000).map((a, k) => {
              const isSel = selected !== null && selected.start === a.start && selected.class === a.class && selected.metric === a.metric;
              return (
                <Table.Tr
                  key={k}
                  onClick={() => onSelect(a)}
                  style={{ cursor: 'pointer' }}
                  bg={isSel ? 'var(--mantine-primary-color-light)' : undefined}
                >
                  <Table.Td ff="monospace">{fmtDateTime(a.start)}</Table.Td>
                  <Table.Td ff="monospace">
                    {a.end === a.start ? '' : nzDay(a.end) === nzDay(a.start) ? fmtTime(a.end) : fmtDateTime(a.end)}
                  </Table.Td>
                  <Table.Td>{a.end > a.start ? duration(a.end - a.start) : ''}</Table.Td>
                  <Table.Td>{label(a.metric)}</Table.Td>
                  <Table.Td>
                    <Badge size="xs" variant="light" color={classColor[a.class]?.[0] ?? 'gray'}>
                      {classLabel[a.class] ?? a.class}
                    </Badge>
                  </Table.Td>
                  <Table.Td>{a.level ?? ''}</Table.Td>
                  <Table.Td>{a.detectedBy ?? ''}</Table.Td>
                  <Table.Td ta="right" ff="monospace">
                    {a.readings ?? ''}
                  </Table.Td>
                  <Table.Td ta="right" ff="monospace">
                    {a.magnitudeKwh === null ? '' : a.magnitudeKwh.toFixed(1)}
                  </Table.Td>
                </Table.Tr>
              );
            })}
          </Table.Tbody>
        </Table>
        {rows.length === 0 && (
          <Text size="sm" c="dimmed" p="sm">
            No anomalies match.
          </Text>
        )}
        {rows.length > 2000 && (
          <Text size="xs" c="dimmed" p="xs">
            Showing the first 2,000 of {rows.length.toLocaleString()}.
          </Text>
        )}
      </ScrollArea.Autosize>
    </>
  );
}

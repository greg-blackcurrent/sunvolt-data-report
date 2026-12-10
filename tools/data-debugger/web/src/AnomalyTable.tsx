// The selected system's anomalies, filterable by metric and class. Clicking a row jumps the chart to it.

import { useMemo, useState } from 'react';
import { Badge, Chip, Group, ScrollArea, Select, Table, Text } from '@mantine/core';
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

  const counts = useMemo(() => {
    const c: Record<string, number> = {};
    for (const a of anomalies) {
      if (metricFilter === 'current' ? a.metric !== metric : metricFilter !== 'all' && a.metric !== metricFilter)
        continue;
      c[a.class] = (c[a.class] ?? 0) + 1;
    }
    return c;
  }, [anomalies, metricFilter, metric]);

  const rows = useMemo(
    () =>
      anomalies.filter(
        (a) =>
          classes.includes(a.class) &&
          (metricFilter === 'all' || a.metric === (metricFilter === 'current' ? metric : metricFilter)),
      ),
    [anomalies, classes, metricFilter, metric],
  );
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
              <Table.Th>Start</Table.Th>
              <Table.Th>End</Table.Th>
              <Table.Th>Duration</Table.Th>
              <Table.Th>Metric</Table.Th>
              <Table.Th>Class</Table.Th>
              <Table.Th>Level</Table.Th>
              <Table.Th>Detected by</Table.Th>
              <Table.Th ta="right">Readings</Table.Th>
              <Table.Th ta="right">kWh</Table.Th>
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

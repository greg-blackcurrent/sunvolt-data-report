// Every system's stitches in one list, to review the fleet's resets, rewinds and jumps without going system by
// system. Filterable and sortable; clicking a row opens it in the chart. Largest offsets come first, since they
// change the cleaned data most.

import { useMemo, useState } from 'react';
import { Alert, Chip, Code, Group, ScrollArea, SegmentedControl, Select, Table, Text, TextInput, UnstyledButton } from '@mantine/core';
import { type Metric, type Stitch, type Stitches, type System, reviewPending, useReview } from './api';
import { fmtTime, nzDay } from './series';
import { ReviewButtons, StatusCell, kwh } from './StitchTable';

const CLASSES: Stitch['class'][] = ['reset', 'rewind', 'jump'];

interface Props {
  data: Stitches;
  systems: System[];
  metrics: Metric[];
  selected: Stitch | null;
  onSelect: (s: Stitch) => void;
}

type SortKey = 'system' | 'start' | 'readings' | 'metric' | 'class' | 'step' | 'offset' | 'detectedBy' | 'status';

interface Column {
  key: SortKey;
  label: string;
  numeric?: boolean;
  title?: string;
  value: (s: Stitch) => string | number | null;
}

export function FleetStitchTable({ data, systems, metrics, selected, onSelect }: Props) {
  const [show, setShow] = useState<'todo' | 'all'>('todo');
  const [classes, setClasses] = useState<string[]>(CLASSES);
  const [metric, setMetric] = useState<string>('all');
  const [search, setSearch] = useState('');
  const [sort, setSort] = useState<{ key: SortKey; desc: boolean }>({ key: 'offset', desc: true });
  const review = useReview();

  const name = useMemo(() => new Map(systems.map((s) => [s.id, s.name])), [systems]);
  const label = (k: string) => metrics.find((m) => m.key === k)?.label ?? k;
  const columns: Column[] = [
    { key: 'system', label: 'System', value: (s) => name.get(s.system) ?? s.system },
    { key: 'start', label: 'Time range', title: 'NZ time. Sorted by start', value: (s) => s.start },
    { key: 'readings', label: 'Readings', numeric: true, title: 'Readings the event spans', value: (s) => s.readings },
    { key: 'metric', label: 'Metric', value: (s) => label(s.metric) },
    { key: 'class', label: 'Class', value: (s) => s.class },
    {
      key: 'step',
      label: 'Step kWh',
      numeric: true,
      title: 'How far the counter fell (or rose). Sorted by size, ignoring sign',
      value: (s) => (s.magnitudeKwh === null ? null : Math.abs(s.magnitudeKwh)),
    },
    {
      key: 'offset',
      label: 'Offset kWh',
      numeric: true,
      title: 'Added to the raw counter from here on. Sorted by size, ignoring sign',
      value: (s) => (s.offsetKwh === null ? null : Math.abs(s.offsetKwh)),
    },
    { key: 'detectedBy', label: 'Detected by', value: (s) => s.detectedBy },
    { key: 'status', label: 'Status', value: (s) => s.status },
  ];

  // Everything but the class filter, so each class chip counts what it would add.
  const base = useMemo(() => {
    const q = search.trim().toLowerCase();
    return data.stitches.filter(
      (s) =>
        (show === 'all' || s.status === 'unreviewed') &&
        (metric === 'all' || s.metric === metric) &&
        (!q || (name.get(s.system) ?? s.system).toLowerCase().includes(q)),
    );
  }, [data.stitches, show, metric, search, name]);

  const counts = useMemo(() => {
    const c: Record<string, number> = {};
    for (const s of base) c[s.class] = (c[s.class] ?? 0) + 1;
    return c;
  }, [base]);

  const rows = useMemo(() => {
    const col = columns.find((c) => c.key === sort.key)!;
    const dir = sort.desc ? -1 : 1;
    return base
      .filter((s) => classes.includes(s.class))
      .sort((a, b) => {
        const x = col.value(a);
        const y = col.value(b);
        if (x === null || y === null) {
          if (x !== y) return x === null ? 1 : -1;
        } else {
          const c = typeof x === 'number' && typeof y === 'number' ? x - y : String(x).localeCompare(String(y));
          if (c !== 0) return c * dir;
        }
        return a.start - b.start;
      });
    // columns is rebuilt each render but only depends on name and metrics.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [base, classes, sort, name, metrics]);

  const sortBy = (c: Column) =>
    setSort((s) => (s.key === c.key ? { key: c.key, desc: !s.desc } : { key: c.key, desc: !!c.numeric }));

  const nSystems = new Set(rows.map((s) => s.system)).size;
  const totalOffset = rows.reduce((t, s) => t + Math.abs(s.offsetKwh ?? 0), 0);
  const unreviewed = data.stitches.filter((s) => s.status === 'unreviewed').length;
  const pending = data.stitches.filter(reviewPending).length;

  if (!data.available) {
    return (
      <Text size="sm" c="dimmed">
        There is no cleaned dataset yet: run <Code>make debugger-clean</Code>.
      </Text>
    );
  }

  return (
    <>
      <Group gap="md" mb="xs" wrap="wrap">
        <SegmentedControl
          size="xs"
          value={show}
          onChange={(v) => setShow(v as 'todo' | 'all')}
          data={[
            { value: 'todo', label: `To review (${unreviewed})` },
            { value: 'all', label: `All (${data.stitches.length})` },
          ]}
        />
        <Select
          size="xs"
          w={140}
          value={metric}
          onChange={(v) => setMetric(v ?? 'all')}
          data={[{ value: 'all', label: 'All metrics' }, ...metrics.map((m) => ({ value: m.key, label: m.label }))]}
          allowDeselect={false}
        />
        <TextInput
          size="xs"
          w={180}
          placeholder="Filter systems"
          value={search}
          onChange={(e) => setSearch(e.currentTarget.value)}
        />
        <Chip.Group multiple value={classes} onChange={setClasses}>
          <Group gap={6}>
            {CLASSES.map((c) => (
              <Chip key={c} value={c} size="xs" variant="outline">
                {c} ({counts[c] ?? 0})
              </Chip>
            ))}
          </Group>
        </Chip.Group>
        <Text size="xs" c="dimmed">
          {rows.length} stitches on {nSystems} systems · {Math.round(totalOffset).toLocaleString()} kWh of offsets
        </Text>
      </Group>
      {pending > 0 && (
        <Alert color="blue" variant="light" py={6} mb="xs">
          <Text size="xs">
            {pending} review {pending === 1 ? "decision isn't" : "decisions aren't"} in the cleaned data yet. Run{' '}
            <Code>make debugger-clean</Code> to apply them.
          </Text>
        </Alert>
      )}
      {review.error && (
        <Alert color="red" variant="light" py={6} mb="xs">
          <Text size="xs">{String(review.error.message)}</Text>
        </Alert>
      )}
      <ScrollArea.Autosize mah={480}>
        <Table highlightOnHover stickyHeader fz="xs" verticalSpacing={4}>
          <Table.Thead>
            <Table.Tr>
              {columns.map((c) => {
                const active = sort.key === c.key;
                return (
                  <Table.Th
                    key={c.key}
                    ta={c.numeric ? 'right' : undefined}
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
              <Table.Th>Review</Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {rows.map((s) => (
              <Table.Tr
                key={s.id}
                onClick={() => onSelect(s)}
                style={{ cursor: 'pointer' }}
                bg={selected?.id === s.id ? 'var(--mantine-primary-color-light)' : undefined}
              >
                <Table.Td>{name.get(s.system) ?? s.system}</Table.Td>
                <Table.Td ff="monospace">{timeRange(s)}</Table.Td>
                <Table.Td ta="right" ff="monospace">
                  {s.readings}
                </Table.Td>
                <Table.Td>{label(s.metric)}</Table.Td>
                <Table.Td>{s.class}</Table.Td>
                <Table.Td ta="right" ff="monospace">
                  {kwh(s.magnitudeKwh)}
                </Table.Td>
                <Table.Td ta="right" ff="monospace">
                  {kwh(s.offsetKwh)}
                </Table.Td>
                <Table.Td>{s.detectedBy ?? ''}</Table.Td>
                <Table.Td>
                  <StatusCell s={s} />
                </Table.Td>
                <Table.Td>
                  <ReviewButtons s={s} review={review} />
                </Table.Td>
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
        {rows.length === 0 && (
          <Text size="sm" c="dimmed" p="sm">
            {show === 'todo' ? 'No stitches match that are still to review.' : 'No stitches match.'}
          </Text>
        )}
      </ScrollArea.Autosize>
    </>
  );
}

/** Start, and end when it differs: just the time on the same NZ day, otherwise the date too. */
function timeRange(s: Stitch): string {
  const start = `${nzDay(s.start)} ${fmtTime(s.start)}`;
  if (s.end === s.start) return start;
  return `${start} – ${nzDay(s.end) === nzDay(s.start) ? fmtTime(s.end) : `${nzDay(s.end)} ${fmtTime(s.end)}`}`;
}

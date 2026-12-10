// The selected system's stitches (resets, rewinds and jumps the cleaner offset), for a person to confirm or
// reject. A decision takes effect on the next clean run. See docs/clean-dataset-plan.md, "Review".

import { useState } from 'react';
import { Alert, Badge, Button, Code, Group, ScrollArea, SegmentedControl, Table, Text } from '@mantine/core';
import { type Metric, type Stitch, type Stitches, reviewPending, useReview } from './api';
import { fmtDateTime } from './series';

interface Props {
  data: Stitches;
  metrics: Metric[];
  selected: Stitch | null;
  onSelect: (s: Stitch) => void;
}

export const kwh = (x: number | null) => (x === null ? '' : `${x > 0 ? '+' : ''}${x.toFixed(1)}`);

const statusBadge: Record<Stitch['status'], [string, string]> = {
  unreviewed: ['yellow', 'Unreviewed'],
  confirmed: ['teal', 'Confirmed'],
  rejected: ['gray', 'Rejected'],
};

export function StitchTable({ data, metrics, selected, onSelect }: Props) {
  const [show, setShow] = useState<'todo' | 'all'>('todo');
  const review = useReview();
  const label = (k: string) => metrics.find((m) => m.key === k)?.label ?? k;
  const pending = data.stitches.filter(reviewPending).length;
  // "To review" keeps a stitch listed until a clean run applies its review, so a decision can still be undone.
  const rows = data.stitches.filter((s) => show === 'all' || s.status === 'unreviewed');

  if (!data.available) {
    return (
      <Text size="sm" c="dimmed">
        This system isn't in the cleaned dataset. Site totals, Fairbank-Farms and systems with no rating are left
        out; otherwise run <Code>make debugger-clean</Code>.
      </Text>
    );
  }

  return (
    <>
      <Group justify="space-between" mb="xs" wrap="wrap">
        <SegmentedControl
          size="xs"
          value={show}
          onChange={(v) => setShow(v as 'todo' | 'all')}
          data={[
            { value: 'todo', label: 'To review' },
            { value: 'all', label: `All (${data.stitches.length})` },
          ]}
        />
        <Text size="xs" c="dimmed">
          Cleaned data built {data.generatedAt ? fmtDateTime(Date.parse(data.generatedAt)) : 'at an unknown time'}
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
      <ScrollArea.Autosize mah={360}>
        <Table highlightOnHover stickyHeader fz="xs" verticalSpacing={4}>
          <Table.Thead>
            <Table.Tr>
              <Table.Th>Start</Table.Th>
              <Table.Th>Metric</Table.Th>
              <Table.Th>Class</Table.Th>
              <Table.Th ta="right" title="How far the counter fell (or rose)">
                Step kWh
              </Table.Th>
              <Table.Th ta="right" title="Added to the raw counter from here on">
                Offset kWh
              </Table.Th>
              <Table.Th>Status</Table.Th>
              <Table.Th>Review</Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {rows.map((s) => {
              const isSel = selected?.id === s.id;
              return (
                <Table.Tr
                  key={s.id}
                  onClick={() => onSelect(s)}
                  style={{ cursor: 'pointer' }}
                  bg={isSel ? 'var(--mantine-primary-color-light)' : undefined}
                >
                  <Table.Td ff="monospace">{fmtDateTime(s.start)}</Table.Td>
                  <Table.Td>{label(s.metric)}</Table.Td>
                  <Table.Td>{s.class}</Table.Td>
                  <Table.Td ta="right" ff="monospace">
                    {kwh(s.magnitudeKwh)}
                  </Table.Td>
                  <Table.Td ta="right" ff="monospace">
                    {kwh(s.offsetKwh)}
                  </Table.Td>
                  <Table.Td>
                    <StatusCell s={s} />
                  </Table.Td>
                  <Table.Td>
                    <ReviewButtons s={s} review={review} />
                  </Table.Td>
                </Table.Tr>
              );
            })}
          </Table.Tbody>
        </Table>
        {rows.length === 0 && (
          <Text size="sm" c="dimmed" p="sm">
            {show === 'todo' ? 'Nothing left to review on this system.' : 'The cleaner made no stitches on this system.'}
          </Text>
        )}
      </ScrollArea.Autosize>
    </>
  );
}

/** The status the cleaned data was built with, and the review still to be applied, if any. */
export function StatusCell({ s }: { s: Stitch }) {
  const [color, text] = statusBadge[s.status];
  return (
    <>
      <Badge size="xs" variant="light" color={color}>
        {text}
      </Badge>
      {reviewPending(s) && (
        <Text span size="xs" c="dimmed" ml={6}>
          → {s.decision === null ? 'cleared' : s.decision === 'confirm' ? 'confirm' : 'reject'} on next run
        </Text>
      )}
    </>
  );
}

/** Confirm and Reject, or who reviewed it and Undo. Clicks don't select the row. */
export function ReviewButtons({ s, review }: { s: Stitch; review: ReturnType<typeof useReview> }) {
  const v = review.variables;
  const busy = review.isPending && v?.system === s.system && v.metric === s.metric && v.start === s.start;
  const act = (decision: 'confirm' | 'reject' | 'clear') => (e: React.MouseEvent) => {
    e.stopPropagation();
    review.mutate({ system: s.system, metric: s.metric, start: s.start, decision });
  };
  if (s.decision === null) {
    return (
      <Group gap={6} wrap="nowrap">
        <Button size="compact-xs" variant="light" color="teal" loading={busy} onClick={act('confirm')}>
          Confirm
        </Button>
        <Button size="compact-xs" variant="light" color="red" loading={busy} onClick={act('reject')}>
          Reject
        </Button>
      </Group>
    );
  }
  return (
    <Group gap={6} wrap="nowrap">
      <Text size="xs" c="dimmed">
        {s.decision === 'confirm' ? 'Confirmed' : 'Rejected'} by {s.reviewedBy}
      </Text>
      <Button size="compact-xs" variant="subtle" loading={busy} onClick={act('clear')}>
        Undo
      </Button>
    </Group>
  );
}

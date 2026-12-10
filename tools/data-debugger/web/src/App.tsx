import { useEffect, useMemo, useState } from 'react';
import dayjs from 'dayjs';
import {
  ActionIcon,
  Alert,
  AppShell,
  Badge,
  Box,
  Group,
  Indicator,
  Loader,
  Paper,
  SegmentedControl,
  Select,
  Stack,
  Switch,
  Text,
  Title,
  Tooltip,
} from '@mantine/core';
import { DatePickerInput } from '@mantine/dates';
import { useWindowEvent } from '@mantine/hooks';
import {
  type Anomaly,
  type MetricKey,
  type Stitch,
  limitFor,
  reviewPending,
  useAnomalies,
  useBaselines,
  useAllStitches,
  useStitches,
  useDays,
  useMetrics,
  useSeries,
  useSystems,
} from './api';
import { Chart, type View } from './Chart';
import { AnomalyTable } from './AnomalyTable';
import { StitchTable } from './StitchTable';
import { FleetStitchTable } from './FleetStitchTable';
import { type PowerMode, computeCleaned, computeEnergy, computePower, nzDay } from './series';
import { C } from './style';

const DEFAULT_SYSTEM = 'Pouarua-Farm-E';
// Classes the chart already marks reading by reading, so they get no shaded band.
const POINT_CLASSES = new Set(['zero', 'zero_leading', 'max64']);

// The view is kept in the URL (?system=&day=&metric=&view=&mode=&inst=&clean=&tab=), so it can be shared or bookmarked.
const initial = new URLSearchParams(window.location.search);

type Tab = 'anomalies' | 'stitches' | 'fleet';
const TABS: Tab[] = ['anomalies', 'stitches', 'fleet'];

export function App() {
  const systems = useSystems();
  const metrics = useMetrics();
  const [systemId, setSystemId] = useState<string | null>(null);
  const [day, setDay] = useState<string>(initial.get('day') ?? dayjs().format('YYYY-MM-DD'));
  const [metric, setMetric] = useState<MetricKey>((initial.get('metric') as MetricKey) ?? 'solar');
  const [view, setView] = useState<View>(initial.get('view') === 'energy' ? 'energy' : 'power');
  const [mode, setMode] = useState<PowerMode>(initial.get('mode') === 'pairwise' ? 'pairwise' : 'changes');
  const [showInst, setShowInst] = useState(initial.get('inst') !== '0');
  const [showClean, setShowClean] = useState(initial.get('clean') !== '0');
  const [tab, setTab] = useState<Tab>(TABS.find((t) => t === initial.get('tab')) ?? 'anomalies');
  const [selectedStitch, setSelectedStitch] = useState<Stitch | null>(null);
  const [zoom, setZoom] = useState<[number, number] | null>(null);
  const [selected, setSelected] = useState<Anomaly | null>(null);

  const system = systems.data?.find((s) => s.id === systemId);
  const metricDef = metrics.data?.find((m) => m.key === metric);
  const limitKw = limitFor(system, metricDef);

  // Pick a starting system once the list arrives (from the URL by id or name), and keep the day inside the
  // system's range.
  useEffect(() => {
    if (!systemId && systems.data?.length) {
      const want = initial.get('system') ?? DEFAULT_SYSTEM;
      const s = systems.data.find((x) => x.id === want || x.name === want) ?? systems.data[0];
      setSystemId(s.id);
      if (!initial.get('day')) setDay(s.lastDay);
    }
  }, [systems.data, systemId]);
  useEffect(() => {
    if (!system) return;
    const p = new URLSearchParams({ system: system.name, day, metric, view, mode });
    if (!showInst) p.set('inst', '0');
    if (!showClean) p.set('clean', '0');
    if (tab !== 'anomalies') p.set('tab', tab);
    window.history.replaceState(null, '', `?${p}`);
  }, [system, day, metric, view, mode, showInst, showClean, tab]);
  useEffect(() => {
    if (system && (day < system.firstDay || day > system.lastDay)) setDay(system.lastDay);
  }, [system, day]);
  useEffect(() => setZoom(null), [day, systemId]);

  const days = useDays(systemId);
  const dayMap = useMemo(() => new Map((days.data ?? []).map((d) => [d.day, d])), [days.data]);
  const series = useSeries(systemId, day, metric);
  const anomalies = useAnomalies(systemId);
  const baselines = useBaselines(systemId);
  const stitches = useStitches(systemId);
  const allStitches = useAllStitches(tab === 'fleet');
  const toReview = stitches.data?.stitches.filter((s) => s.decision === null && s.status === 'unreviewed').length ?? 0;
  const pendingRuns = stitches.data?.stitches.filter(reviewPending).length ?? 0;
  const baseline = baselines.data?.find((b) => b.metric === metric);

  const power = useMemo(
    () => (series.data ? computePower(series.data, limitKw, mode) : null),
    [series.data, limitKw, mode],
  );
  // Energy always uses value-change flags, so the toggle only changes the power view.
  const energy = useMemo(() => {
    if (!series.data) return null;
    const flags = mode === 'changes' && power ? power.flags : computePower(series.data, limitKw, 'changes').flags;
    return computeEnergy(series.data, flags, limitKw);
  }, [series.data, power, mode, limitKw]);

  const cleaned = useMemo(() => (series.data ? computeCleaned(series.data, mode) : null), [series.data, mode]);

  const dayAnomalies = useMemo(() => {
    const s = series.data;
    if (!s || !anomalies.data) return [];
    return anomalies.data.filter(
      (a) => a.metric === metric && !POINT_CLASSES.has(a.class) && a.end >= s.dayStart && a.start < s.dayEnd,
    );
  }, [anomalies.data, series.data, metric]);

  const step = (n: number) => {
    const next = dayjs(day).add(n, 'day').format('YYYY-MM-DD');
    if (!system || (next >= system.firstDay && next <= system.lastDay)) setDay(next);
  };
  useWindowEvent('keydown', (e) => {
    const tag = (e.target as HTMLElement)?.tagName;
    if (tag === 'INPUT' || tag === 'TEXTAREA') return;
    if (e.key === 'ArrowLeft') step(-1);
    if (e.key === 'ArrowRight') step(1);
  });

  const selectAnomaly = (a: Anomaly) => {
    setSelected(a);
    setMetric(a.metric);
    setDay(nzDay(a.start));
  };
  const selectStitch = (s: Stitch) => {
    setSelectedStitch(s);
    setSystemId(s.system);
    setSelected(null);
    setMetric(s.metric);
    setDay(nzDay(s.start));
  };

  if (systems.error) return <Alert color="red" m="md">{String(systems.error)}</Alert>;
  if (!systems.data || !metrics.data) return <Loader m="md" />;

  const counts = dayMap.get(day);

  return (
    <AppShell padding="md">
      <AppShell.Main>
        <Stack gap="md" maw={1600} mx="auto">
          <Group justify="space-between" align="baseline" wrap="wrap">
            <Title order={3}>Sunvolt data debugger</Title>
            {system && (
              <Group gap="xs">
                {system.inverterKw !== null ? (
                  <Badge variant="light">{system.inverterKw} kW</Badge>
                ) : (
                  <Badge color="gray" variant="light">
                    no rating
                  </Badge>
                )}
                {system.hasBattery === false && <Badge color="gray" variant="light">PV only</Badge>}
                {system.isSiteTotal && (
                  <Tooltip label={`Sum of ${system.units?.join(' + ')}`}>
                    <Badge color="grape" variant="light">
                      site total
                    </Badge>
                  </Tooltip>
                )}
                {system.confidence && system.confidence !== 'high' && (
                  <Badge color="yellow" variant="light">
                    rating: {system.confidence}
                  </Badge>
                )}
                <Text size="xs" c="dimmed" ff="monospace">
                  {system.id}
                </Text>
              </Group>
            )}
          </Group>

          <Group gap="sm" wrap="wrap" align="end">
            <Select
              label="System"
              searchable
              w={280}
              value={systemId}
              onChange={(v) => {
                if (v) {
                  setSystemId(v);
                  setSelected(null);
                  setSelectedStitch(null);
                }
              }}
              data={systems.data.map((s) => ({
                value: s.id,
                label: s.inverterKw ? `${s.name} · ${s.inverterKw} kW` : s.name,
              }))}
              allowDeselect={false}
              maxDropdownHeight={420}
            />
            <Group gap={4} align="end">
              <ActionIcon variant="default" size="lg" onClick={() => step(-1)} aria-label="Previous day">
                ‹
              </ActionIcon>
              <DatePickerInput
                label="Day"
                w={150}
                value={day}
                onChange={(v) => v && setDay(v)}
                minDate={system?.firstDay}
                maxDate={system?.lastDay}
                valueFormat="ddd D MMM YYYY"
                getDayProps={(d) => (dayMap.has(d) ? {} : { style: { opacity: 0.35 } })}
                renderDay={(d) => {
                  const n = dayMap.get(d)?.anomalies ?? 0;
                  return (
                    <Indicator size={5} color="orange" offset={-3} disabled={n === 0}>
                      <div>{dayjs(d).date()}</div>
                    </Indicator>
                  );
                }}
              />
              <ActionIcon variant="default" size="lg" onClick={() => step(1)} aria-label="Next day">
                ›
              </ActionIcon>
            </Group>
            <Select
              label="Metric"
              w={130}
              value={metric}
              onChange={(v) => v && setMetric(v as MetricKey)}
              data={metrics.data.map((m) => ({ value: m.key, label: m.label }))}
              allowDeselect={false}
            />
            <Box>
              <Text size="sm" fw={500} mb={2}>
                View
              </Text>
              <SegmentedControl
                value={view}
                onChange={(v) => setView(v as View)}
                data={[
                  { value: 'power', label: 'Power' },
                  { value: 'energy', label: 'Accumulator' },
                ]}
              />
            </Box>
            {view === 'power' && (
              <Box>
                <Text size="sm" fw={500} mb={2}>
                  Power from
                </Text>
                <SegmentedControl
                  value={mode}
                  onChange={(v) => setMode(v as PowerMode)}
                  data={[
                    { value: 'changes', label: 'Value changes' },
                    { value: 'pairwise', label: 'Pairwise' },
                  ]}
                />
              </Box>
            )}
            <Switch
              mb={8}
              label={view === 'power' ? 'Instantaneous power' : 'Virtual accumulator'}
              checked={showInst}
              onChange={(e) => setShowInst(e.currentTarget.checked)}
            />
            <Tooltip
              label="This system or counter isn't in the cleaned dataset"
              disabled={!!cleaned || !series.data}
            >
              <Switch
                mb={8}
                label="Cleaned"
                checked={showClean && !!cleaned}
                disabled={!cleaned}
                onChange={(e) => setShowClean(e.currentTarget.checked)}
              />
            </Tooltip>
          </Group>

          <Paper withBorder p="sm">
            <Group justify="space-between" mb={4} wrap="wrap">
              <Legend view={view} showInst={showInst} showClean={showClean && !!cleaned} limitKw={limitKw} />
              <Group gap="sm">
                {series.isFetching && <Loader size="xs" />}
                <Text size="xs" c="dimmed">
                  {counts ? `${counts.readings.toLocaleString()} readings` : 'no readings'}
                  {dayAnomalies.length > 0 && ` · ${dayAnomalies.length} anomalies`}
                  {zoom && ' · zoomed (double-click to reset)'}
                </Text>
              </Group>
            </Group>
            {baseline && (
              <BaselineNote
                kind={baseline.kind}
                ratio={baseline.ratio}
                noRef={baseline.noRef}
                label={metricDef?.label ?? metric}
              />
            )}
            {series.error && <Alert color="red">{String(series.error)}</Alert>}
            {series.data && power && energy && (
              <Chart
                series={series.data}
                power={power}
                energy={energy}
                view={view}
                showInst={showInst}
                cleaned={cleaned}
                showClean={showClean}
                limitKw={limitKw}
                anomalies={dayAnomalies}
                highlight={selected}
                zoom={zoom}
                onZoom={setZoom}
              />
            )}
          </Paper>

          <Paper withBorder p="sm">
            <SegmentedControl
              mb="xs"
              value={tab}
              onChange={(v) => setTab(v as Tab)}
              data={[
                { value: 'anomalies', label: 'Anomalies' },
                {
                  value: 'stitches',
                  label: `Stitches${toReview ? ` · ${toReview} to review` : ''}${pendingRuns ? ` · ${pendingRuns} not applied` : ''}`,
                },
                { value: 'fleet', label: 'All stitches' },
              ]}
            />
            {tab === 'anomalies' &&
              (anomalies.data ? (
                <AnomalyTable
                  anomalies={anomalies.data}
                  metrics={metrics.data}
                  metric={metric}
                  selected={selected}
                  onSelect={selectAnomaly}
                />
              ) : (
                <Loader size="sm" />
              ))}
            {tab === 'stitches' &&
              (stitches.data ? (
                <StitchTable
                  data={stitches.data}
                  metrics={metrics.data}
                  selected={selectedStitch}
                  onSelect={selectStitch}
                />
              ) : (
                <Loader size="sm" />
              ))}
            {tab === 'fleet' &&
              (allStitches.data ? (
                <FleetStitchTable
                  data={allStitches.data}
                  systems={systems.data}
                  metrics={metrics.data}
                  selected={selectedStitch}
                  onSelect={selectStitch}
                />
              ) : (
                <Loader size="sm" />
              ))}
          </Paper>
        </Stack>
      </AppShell.Main>
    </AppShell>
  );
}

function Legend({
  view,
  showInst,
  showClean,
  limitKw,
}: {
  view: View;
  showInst: boolean;
  showClean: boolean;
  limitKw: number;
}) {
  const line = (color: string, label: string, dashed = false) => (
    <Group gap={6} wrap="nowrap">
      <svg width={18} height={8}>
        <line x1={0} x2={18} y1={4} y2={4} stroke={color} strokeWidth={2} strokeDasharray={dashed ? '4 3' : undefined} />
      </svg>
      <Text size="xs">{label}</Text>
    </Group>
  );
  const dot = (color: string, label: string) => (
    <Group gap={6} wrap="nowrap">
      <svg width={10} height={10}>
        <circle cx={5} cy={5} r={4} fill={color} />
      </svg>
      <Text size="xs">{label}</Text>
    </Group>
  );
  return (
    <Group gap="md" wrap="wrap">
      {line(C.acc, view === 'power' ? 'Counter power' : 'Counter since midnight')}
      {showInst && line(C.inst, view === 'power' ? 'Instantaneous' : 'Virtual (integrated instantaneous)')}
      {showClean && line(C.clean, view === 'power' ? 'Cleaned counter power' : 'Cleaned since midnight (□ filled)', true)}
      {view === 'power' && line(C.range, `Limit ${limitKw} kW`, true)}
      {dot(C.zero, 'Zero reading')}
      {dot(C.range, 'Out of range / 64-bit max')}
    </Group>
  );
}

/** Explains a counter whose instantaneous power doesn't track it 1:1, since that changes what out-of-sync means. */
function BaselineNote({ kind, ratio, noRef, label }: { kind: string; ratio: number; noRef: number; label: string }) {
  if (kind === 'scaled') {
    return (
      <Alert color="grape" variant="light" py={6} mb="xs">
        <Text size="xs">
          Instantaneous {label.toLowerCase()} normally reads {ratio.toFixed(2)}× this counter. Out-of-sync is checked
          against that ratio, so only changes from it are flagged; the virtual accumulator isn't scaled.
        </Text>
      </Alert>
    );
  }
  if (kind === 'no_reference') {
    return (
      <Alert color="gray" variant="light" py={6} mb="xs">
        <Text size="xs">
          Instantaneous power doesn't measure this counter: it is under 10% of the counter in {Math.round(noRef * 100)}%
          of windows. {label} isn't checked for out-of-sync.
        </Text>
      </Alert>
    );
  }
  return null;
}

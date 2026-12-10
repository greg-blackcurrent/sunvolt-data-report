
# Data Debugger

A local tool for finding data discrepancies in Sunvolt data, one system and one day at a time. It plots the
energy accumulators as power (or as raw energy), marks bad readings, lists detected anomalies, and compares the
accumulators against the inverter's instantaneous power.

Source data: `sunvolt-2026-12-08.duckdb` (`inverter_data`: 19M readings, 106 systems, Aug 2024 to Dec 2026).

Background:
- [Energy counter anomalies across the fleet](https://claude.ai/artifact/SwncGGh7J5MFnHguk2jMNH)
- [docs/energy-counter-anomalies-plan.md](../../docs/energy-counter-anomalies-plan.md): detection rules
- `tools/counter-anomalies/detect.js`: the JS detector this tool ports to Go (with changes, see Precompute)


## What the data says (checked 2026-12-10)

- **Sampling:** about half the systems report every 30 s and half every 5 minutes (since Feb 2026). A day is
  288 to 2,880 readings. Christensen-Farms also has bursts of readings < 10 s apart (380k in Nov), mostly
  identical duplicates.
- **Query speed:** one system-day from `inverter_data` takes about 20 ms. A separate readings table isn't needed.
- **Counter resolution:** 0.1 kWh on 68 of 82 systems, and up to 1 kWh on a few (FLO). At 30 s sampling,
  0.1 kWh is a 12 kW step in pairwise power, so pairwise mode will look quantized.
- **Instantaneous power matches the counters.** Over a week across about 70 systems, integrated instantaneous
  energy divided by the counter delta has a median of 1.00 (10th–90th percentile 0.99–1.00 for PV). The
  mapping and signs are confirmed (see Metrics). `TotalPower` is about 4% low, so don't use it.
- **Instantaneous power has its own blips** (PV peaks of 9,605 kW and 128,857 kW). It has to be cleaned with
  the same limits before it is used as a reference.
- **Modbus block failures take instantaneous power with them:** when the PV counter reads 0, `Ppv1Wattage` is
  also 0 in 82% of cases. Instantaneous zeros inside a counter-zero run are suspect, not real.
- **Out-of-sync is detectable.** Measured over the same reading intervals, a threshold of 2 kWh or 20% flags
  0.8% of 30 minute PV windows. Requiring 2+ consecutive windows gives 367 runs on 24 systems from Oct to Dec,
  led by Gavins-Goats (instantaneous power consistently above the counter).


## Stack

- **Backend:** Go, `github.com/duckdb/duckdb-go/v2` (same version as `tools/dev-ingestor`).
- **Frontend:** Vite + React + TypeScript, Mantine (UI and `@mantine/dates` for the calendar), TanStack Query.
  Charts are D3 or hand-coded SVG/canvas.
- **Serving:** `vite build` output is embedded in the Go binary with `go:embed`. In dev, Vite proxies `/api` to
  the Go server.
- **Storage:** the source DB is ATTACHed read-only. Precomputed data goes in a sidecar
  `sunvolt-2026-12-08-debugger.duckdb` at the repo root (matched by the `sunvolt-*.duckdb` gitignore), so the
  source archive is never modified.

```
tools/data-debugger/
  main.go             # subcommands: precompute, serve
  sql/                # precompute SQL (system_rating.sql exists)
  detect/             # Go anomaly detector and out-of-sync detection
  server/             # HTTP API
  web/                # Vite app; web/dist embedded
```


## Metrics

| Metric | Accumulator (kWh) | Instantaneous power (W) | Limit |
|---|---|---|---|
| Solar | `TotalAccumulatedSolar` | `Ppv1Wattage + Ppv2Wattage + Ppv3Wattage` | `pv_limit_kw` |
| Charge | `AccumulatedLifetimeCharge` | `BatteryWattage` > 0 | `battery_limit_kw` |
| Discharge | `AccumulatedLifetimeDischarge` | −`BatteryWattage` where < 0 | `battery_limit_kw` |
| Import | `TotalAccumulativePowerFromGrid` | `GridWattage` > 0 | `grid_limit_kw` |
| Export | `TotalAccumulativePowerToGrid` | −`GridWattage` where < 0 | `grid_limit_kw` |

The signs were checked against the counters: charge/`BatteryWattage+` 1.00, discharge/`BatteryWattage−` 1.00,
import/`GridWattage+` 1.02, export/`GridWattage−` 1.00. `Ppv3Wattage` is non-zero on 38 of 71 systems.


## System ratings

Stored in `system_rating`, built by `tools/data-debugger/sql/system_rating.sql` (already run, so the table is
in `sunvolt-2026-12-08-debugger.duckdb`).

Ratings are inferred from **typical daily peaks** (p99 of each day's peak), not raw maxima, so blips don't move
them:
- **Battery peak** is the main signal. It is a hard inverter ceiling: about 22, 55, 108 or 216 kW.
- **PV peak** comes only from 10:00–15:00 NZ time. PV-only units clip at about 1.13× rating (52 or 113 kW). On
  hybrids, PV is DC string power and reaches about 1.85× the rating (up to 185 kW on 100 kW units), so the old
  144 kW PV limit is too low.
- **Grid peak** isn't used for the rating. Sub-units often see the whole site's grid meter (FLO-ETC50: 157 kW
  on a 50 kW unit).

| Rating | Systems |
|---|---|
| 200 kW | 6 site totals (Gavins-Goats, Kaiwaiwai-Farms, NZGB-Hastings, Martinborough-P-and-K, Trinity Holdings Ltd, VN_KM-Thomas) |
| 150 kW | FLO (ETC100 + ETC50) |
| 100 kW | 37 (29 hybrid, 8 PV-only) |
| 50 kW | 26 (19 hybrid, 7 PV-only clipping at 52 kW) |
| 20 kW | 12 |

Columns: `battery_id, name, inverter_kw, has_battery, is_site_total, units, pv_limit_kw, battery_limit_kw,
grid_limit_kw, confidence (high | low if < 30 days | manual), days, bat99, pv99, grid99, computed_at`.

Limits:
- `pv_limit_kw` = max(2 × rating, 1.15 × observed PV peak). Systems can generate up to 2× their rating: PV is
  DC string power (up to 2.1× seen).
- `battery_limit_kw` = 1.12 × rating. Battery power is a hard inverter limit: p99.9 is 1.04× rating across
  10.7M readings since June 2026.
- `grid_limit_kw` = max(2 × rating, 1.2 × observed grid peak). Grid counters often see the whole site.
- A site total's rating is the sum of its units' ratings.

Manual overrides are at the end of the SQL file. Trinity Holdings 2 is set to 100 kW: its battery is small,
but its PV matches its 100 kW sibling.

Notes:
- Gavins-Goats is a site total of two 100 kW units. The battery peak is 216 kW, which contradicts the earlier
  note in the anomalies plan. That is why the fleet report has 171 "sustained" events there.
- Low confidence (< 30 days of data): Headlands, Anstis-Farms, Hillcrest, Homefield, Camp Hill Ltd.
- Ratings come from the whole history. If a unit was swapped, add a date range then (not needed yet).


## Days

A day is midnight to midnight in `Pacific/Auckland`, DST-aware, so some days are 23 or 25 hours long. The API
takes a date (`2026-10-10`) and the server converts it to a UTC range.


## Daily chart

### Controls

```
[System v]  [<] [2026-10-10] [>]  [Solar v]  [Power | Accumulator]  [Pairwise | Value changes]  [x] Instantaneous
```

- **System:** searchable select (Mantine `Select`), showing name, rating and battery id.
- **Previous / Next:** step one day.
- **Date:** opens a calendar. Days with no data are dimmed, and days with anomalies get a dot (from `/api/days`).
- **Metric:** Solar, Charge, Discharge, Import, Export.
- **View:** Power (kW) or Accumulator (kWh). See below.
- **Power calculation:** switches the accumulator power calculation. Defaults to *value changes*. Only shown in
  Power view.
- **Instantaneous:** shows or hides the instantaneous series (power, or the virtual accumulator).
- Keyboard: `←` and `→` for previous and next day.
- Zoom: drag a brush to zoom into part of the day, and double-click to reset. Zoom state resets when the day
  changes.

### Power view

- x: time across the local day. y: kW, from 0 to the metric's limit for the system (see Metrics). The domain is
  clamped, so outliers can't blow out the scale.
- **Accumulator power:** for each pair of good readings `a` and `b`: `P = (E_b - E_a) / (t_b - t_a)`, in kW.
  Draw a step-after line, with a short vertical tick at each sample time to show the raw sample resolution.
  - **Value changes (default):** `a` is the reading where the current value *first appeared*, and `b` is the
    next reading with a different value. This smooths out the counters' hold-then-catch-up pattern, and matches
    how the detector measures rates.
  - **Pairwise:** `a` and `b` are adjacent readings. This shows the hold-then-catch-up pattern and the counter's
    quantization.
- **Instantaneous power:** a second step-after line in a contrasting colour. Values above the limit are drawn
  at the top edge with a marker.

### Accumulator view

Shows energy so the counter itself can be inspected.
- **y:** kWh **since midnight**. The raw counter is plotted minus its first good value of the day, since lifetime
  values (about 70,000 kWh) would hide a day's change on an absolute scale. The tooltip shows the absolute
  counter value.
- **Raw accumulator:** each reading as a point, joined by a step-after line. Bad readings (zero, max64) are
  marks on the x-axis, not plotted values. Resets and jumps show as steps.
- **Virtual accumulator:** the cleaned instantaneous power integrated through the day (trapezoidal, starting at
  0, and not integrating across gaps longer than 10 minutes, with gaps marked). Divergence between the two
  lines is the out-of-sync signal in energy terms. A blip shows as the raw line leaving the virtual one and
  coming back.
- The bottom of the tooltip shows the running difference (raw − virtual) in kWh.

### Bad readings

These are excluded from the power calculation. The previous good reading carries forward to the next good one.

| Condition | Mark |
|---|---|
| Accumulator value is exactly 0 | Red point at y = 0 |
| Computed power < 0, or above the metric's limit | Orange point at y = 0 |
| Accumulator value > 1.8e17 (Modbus 64-bit max) | Orange point at y = 0 |
| Instantaneous power above the limit | Marker at the top edge, excluded from the virtual accumulator |
| Instantaneous power 0 while the counter reads 0 | Treated as missing (block read failure), not as 0 kW |

### Anomaly shading

Each anomaly overlapping the visible range gets a shaded vertical band, coloured by class (blip, reset, jump,
out of sync). Bands are drawn behind the data, in both views. Hovering a band shows its class, start and end,
and magnitude.

### Hover

A crosshair snaps to the nearest sample. The tooltip shows the time (local, with seconds), the raw accumulator
value, the accumulator power, the instantaneous power, and any flags (zero, out of range, inside an anomaly).


## Anomaly table

Shows the selected system's anomalies, with filters for metric and class, sorted by start time.

Columns: metric, class, level (single, short, long), detected by (rate | energy), start, end, duration,
readings, magnitude (kWh, or kW for out-of-sync).

Clicking a row switches to that day and metric. For multi-day events, it goes to the start day. The matching
band in the chart is highlighted.


## Precompute

`data-debugger precompute --src sunvolt-2026-12-08.duckdb --out sunvolt-2026-12-08-debugger.duckdb`

Steps run in order. `system_rating` comes first, because everything else uses its limits.

### 1. System ratings

Run `sql/system_rating.sql` (see System ratings).

### 2. Counter anomalies (Go detector)

Based on `detect.js`, which is sound for gross faults. The parts kept:
- zero and max64 runs, including *not counting yet* commissioning zeros
- measuring rates from when the last trusted value **first appeared**, with a 5 minute minimum window
- slack of max(0.25 kWh, counter resolution); any fall larger than the slack is a fault
- look-ahead pairing (up to 7 days) into blips (single, short, long), resets and jumps

What changes, and why:
1. **Per-system limits from `system_rating`, one level.** The JS version uses two global levels (100/200 kW,
   PV 144/288). Blips on the 38 systems rated 50 kW or less are invisible under those limits. Normal 185 kW
   solar on a 100 kW hybrid gets flagged as *suspect*.
2. **Grid limits from `grid_limit_kw`**, not the inverter rating.
3. **Expected-energy check where instantaneous power is clean.** For each step, compare the counter delta with
   the integrated instantaneous power over the same interval: implausible if
   `|ΔE - ∫P dt| > max(slack, 20% of ∫P dt) + tolerance`. The counters match instantaneous power to about 1%,
   so this catches blips far smaller than the rate limit allows. Fall back to the rate limit where
   instantaneous power is missing or bad. Record which test fired (`detected_by`).
4. **Tighter returns.** A blip's return reading must be plausible from the last trusted value. With the rate
   limit alone, that allowance grows by the rating × elapsed time, so it is thousands of kWh after a day. Use
   the expected energy over the gap where available.
5. **Drop the *sustained* merge.** It existed to hide runs of over-limit rises caused by wrong limits (171 of 202
   on Gavins-Goats, a 2×100 kW total). With correct limits, a sustained over-limit run is a real anomaly.

Added while building (see `detect/`):
- **Rate margin.** The rate check allows 1.5× the system limit. Without it, timestamp jitter at full output
  gave 20 kW systems hundreds of false jumps. Smaller faults are left to the energy check.
- **Energy-check failures that never return aren't events.** They are usually instantaneous power that is wrong
  (Gavins-Goats export reads 0 while the counter rises normally), which shows up as out-of-sync instead. Their
  return search is capped at 24 hours.
- **A blip's return allows for energy produced since the bad reading.** Without that, small blips never return,
  because the counter keeps rising past the bad value.
- **Jumps or resets less than 1 hour apart merge into one event** (still `jump` or `reset`, with
  `detail.steps`). NZGB-Hastings import switches to a garbage scale (about 1.36e15) on 2026-06-08 and jumps on
  every step after it: 370 events became a handful.

Check the port against JS: run both on the 2026-12-08 archive with JS limits forced to match, and diff the
event lists. Then compare the new detector against JS and review the differences on a few systems.

### 3. Out-of-sync ranges

For each system and metric, compare energy over 30 minute windows (step: 5 minutes, configurable). Both sides
are summed **per reading interval**, so they cover the same time span (a bucket's min-to-max counter delta
doesn't):
- `E_inst`: trapezoidal integral of cleaned instantaneous power over each interval, skipping intervals longer
  than 10 minutes
- `E_acc`: the counter delta over the same intervals, using good readings only
- **Baseline per counter.** Over its whole history, take the median of `E_inst / E_acc` over windows where the
  counter moved more than 2 kWh (needs 50+ windows):
  - `no_reference`: instantaneous energy is under 10% of the counter's in more than 80% of windows (e.g.
    `GridWattage` never negative on a unit whose export counter is the site meter). Not checked.
  - `scaled`: the median is off 1 by more than 5% and steady (IQR under 30% of the median), e.g. a site
    meter shared by three units reads 0.34. Windows are compared against `k = median`, so only changes from the
    normal ratio are flagged.
  - `normal` (k = 1) or `few` (too little data; k = 1).
  Stored in `sync_baseline`, and shown above the chart when it isn't normal.
- Flag a window when `|E_inst - k·E_acc| > max(3 kWh, 25% of max(E_inst, k·E_acc))`.
- Merge consecutive flagged windows into one range, if it lasts at least 60 minutes from first to last window
  start. With overlapping windows, one bad interval flags 6 windows in a row.

Tuning (2026-12-10): with 2 kWh / 20% / 30 min and no baseline, there were 2,759 ranges, 798 of them from the
15 counters that never track instantaneous power 1:1. The baseline removes those, and 3 kWh / 25% / 60 min
removes battery direction changes and 5-minute sampling noise: 785 ranges, median peak 12 kWh per window.
Sampled ranges were all real (MacHops export: inst 0 vs counter 184 kWh; Gavins-Goats import: 301 vs 2 kWh).
- Skip windows that overlap a counter anomaly or have too little data (below about 50% coverage).

Store the per-window diffs too (`sync_window`), so the thresholds can be tuned without recomputing everything.
Only windows with at least 0.1 kWh are kept; that is still 7.9M rows, so query it by `battery_id` and `metric`.

Day index: dropped. `/api/days` counts readings and anomalies per NZ day on the fly (about 50 ms).

### Tables (`sunvolt-2026-12-08-debugger.duckdb`)

```sql
system_rating(...)   -- see System ratings (exists)
anomaly(battery_id, metric, class, level, detected_by, start_ts, end_ts, readings, magnitude_kwh, detail JSON)
sync_window(battery_id, metric, start_ts, end_ts, e_inst_kwh, e_acc_kwh, coverage)
meta(key, value)     -- source db path, generated_at, thresholds used
```

Out-of-sync ranges go in `anomaly` with `class = 'out_of_sync'`.


## API

All responses are JSON. Times are epoch ms in UTC, and the client formats them in NZ time.

| Endpoint | Returns |
|---|---|
| `GET /api/systems` | `[{id, name, first_day, last_day, inverter_kw, pv_limit_kw, battery_limit_kw, grid_limit_kw}]` |
| `GET /api/days?system=` | Day index rows for the calendar |
| `GET /api/series?system=&day=&metric=` | Raw readings for the day: `t[]`, `acc[]` (kWh), `inst[]` (kW) |
| `GET /api/anomalies?system=&metric=&class=` | Anomaly rows |

The client computes both power modes, the virtual accumulator and the bad-reading flags, so switching views
needs no round trip.

`/api/series` should also return the last good reading before midnight, so the first interval of the day has
a starting point.


## Status (2026-12-10)

Built: precompute (ratings, detector, out-of-sync), the server, and the UI with both views, both power modes,
anomaly bands, the anomaly table with jump-to-day, calendar dots, drag-to-zoom, keyboard navigation and URL
state. See [README.md](README.md) to run it.

First precompute (6 minutes), compared with the JS fleet report:

| Class | Detected by | Events | JS |
|---|---|---|---|
| Zero runs | value | 10,392 | 10,393 |
| Not counting yet | value | 313 | — |
| 64-bit max runs | value | 20 | 20 |
| Blips | rate | 2,687 | 2,932 |
| Blips | energy | 191 | — |
| Resets | rate | 168 | 112 |
| Jumps | rate | 45 (65 before the 2× limits) | 224 + 202 sustained |
| Out of sync | sync | 785 after tuning (2,759 before) | — |

UI decisions made while building:
- **Instantaneous power is joined linearly**, since it is a point sample. A step-after line made it look one
  interval behind the counter power.
- **No bands for zero, 64-bit max or not-counting-yet runs.** The chart marks them reading by reading, and on
  systems like Fairbank-Farms the bands covered the chart. The table hides zero runs by default for the same
  reason (its chip still shows the count).
- **Sample ticks are drawn only when samples are at least 4 px apart.** Otherwise they smear into the line.
- **Sidecar reload.** The server copies `system_rating` and `anomaly` into memory and reloads them when the
  sidecar file changes, so precompute can run while it serves.

Next:
- Out-of-sync is still mostly grid (export 335, import 266 of 785), on site totals and sub-units where the
  counter and `GridWattage` cover different scopes for weeks at a time. Those show up as one range per day; a
  regime that lasts weeks could be merged into one event.
- AgVance-Rolleston1: its grid counters look like the site's meter (export at 95–130 kW midday on a 50 kW
  PV-only unit). Its grid limit should come from the counter, not `GridWattage`.
- 18 systems have no rating and are skipped. Most are duplicate rows with no readings (NZGB-Hastings-1 and -2
  each have an empty twin).


## Open questions

- In pairwise mode, should an out-of-range step mark only reading `b`, or both readings?
- Out-of-sync and expected-energy tolerances: settle after looking at the `sync_window` distributions.
- Gavins-Goats: is the gap between instantaneous power and the counter a counter fault or a measurement
  difference? Check when the tool is up.

# Cleaned counter dataset: plan

Goal: a cleaned copy of the Sunvolt lifetime energy counters, as one long table
`counter_clean(system_id, time, metric, value)`, with the fake artifacts removed: blips, stale values,
rewinds, resets, Modbus zeros and sentinels. It is built from `sunvolt-2026-12-08.duckdb` and never
modifies it.

This builds on [energy-counter-cleanup-plan.md](energy-counter-cleanup-plan.md), which still holds for
anything not changed here (raw kept unchanged, one flag per reading, the whole-record rule, the monotonic
guard). What's new since then:
- the data debugger's Go detector, with per-system ratings and limits;
- instantaneous power, which matches the counters within about 1% on most systems;
- the simultaneous drops found on 2026-12-10, in the
  [Simultaneous counter drops](https://claude.ai/artifact/YQ9NTRDXP319ej8RhCfWrN) artifact (stale blips,
  rewinds, 32-bit wraps).

## Decisions (2026-12-10)

- **Built in Go**, as a `clean` subcommand of `tools/data-debugger`, reusing `detect/`, `system_rating`
  and `sync_baseline`. Output: `sunvolt-2026-12-08-clean.duckdb`. The debugger shows raw and cleaned side
  by side. The ingest path can port the same Go code later.
- **Table shape:** `counter_clean(system_id, time, metric, value)`, with a row only where there is a
  usable cleaned value. Gaps, duplicates and commissioning readings have no row.
- **Flags live in a side table**, `counter_clean_flags`, with one row per raw reading and metric,
  including removed ones: raw value, cleaned value, flag and offset.
- **Metrics:** the five counters, named by their portal tags: `pv_kwh`, `charge_kwh`, `discharge_kwh`,
  `import_kwh` and `export_kwh`. No derived load counter, and no instantaneous power.
- **Systems left out:**
  - The seven site totals (Kaiwaiwai-Farms, Gavins-Goats, NZGB-Hastings, Trinity Holdings Ltd,
    Martinborough-P-and-K, VN_KM-Thomas, FLO). Consumers sum the units.
  - Fairbank-Farms.
  - Systems with no rating, which have no readings.
  - Counters that never read a valid value on a system, such as charge on a PV-only unit.
- **A single bad reading is deleted**, not filled. Its neighbours already carry the counter, so there's
  nothing to estimate.
- **Filling bad spans of 2 or more readings:** use integrated instantaneous power where it can be
  trusted (see Filling). Otherwise interpolate linearly for 1 hour or less, and leave a gap beyond that.
- **Outages aren't filled.** A stretch with no readings stays a gap. The counter's catch-up step after it
  carries the energy.
- **Resets and rewinds:** stitch them automatically with an offset, and put each one on a review list.
  Cleaning doesn't wait for review. A person confirms or rejects each stitch in the data debugger (see
  Review).

## Tables (`sunvolt-2026-12-08-clean.duckdb`)

```sql
counter_clean(system_id VARCHAR, time TIMESTAMPTZ, metric VARCHAR, value DOUBLE)  -- usable rows only
counter_clean_flags(system_id, time, metric, raw DOUBLE, value DOUBLE, flag VARCHAR, offset_kwh DOUBLE)
counter_events(system_id, metric, class, start_ts, end_ts, readings, magnitude_kwh, offset_kwh,
               detected_by, status)   -- status: unreviewed | confirmed | rejected
meta(key, value)                       -- source, run time, thresholds, counts
```

`counter_clean` has a primary key on `(system_id, metric, time)`. Its `value` never decreases within a
system and metric.

## Flags

| Flag | Applies to | Row in `counter_clean` |
|---|---|---|
| `ok` | a plausible reading (`value = raw + offset`) | yes |
| `duplicate` | an extra record less than half a polling interval after a good one, with nothing newer (FLO) | no |
| `invalid` | 0 after first counting, negative, ≥ 1.8e17, or a 32-bit wrap (see Detection) | filled, deleted or none |
| `blip` | implausible, and back within the lookahead | filled, deleted or none |
| `stale` | the reading repeats an earlier reading's values (see Detection) | filled, deleted or none |
| `deleted` | a bad span of a single reading: removed, not filled | no |
| `filled_inst` | a bad reading filled from instantaneous power | yes |
| `interpolated` | a bad reading in a span of 1 h or less, filled linearly | yes |
| `gap` | a bad reading in a span over 1 h, with no usable instantaneous power | no |
| `reset` / `rewind` / `jump` | the reading where a stitch starts; later readings carry the new offset | yes |
| `commissioning` | before the counter first counts | no |

**Whole-record rule (unchanged):** when 2 or more counters on one reading are bad, all five are treated
as bad. This catches the stale blips, where some counters happen to land within the slack.

## Detection: changes to `detect/`

1. **Stale snapshots.** A reading is `stale` when its five counters exactly match an earlier reading's
   from more than a minute before, and at least one counter fell. A hash of recent tuples per system
   makes this constant time. Seen on Pouarua-Farm-E (13 times, Oct–Nov 2026), Mundtville-826 (4 in an
   hour on 2026-03-13), Mundtville-716 and CB-Farms.
2. **Rewind vs long blip.** A return must land near the expected value, not just climb back past the
   old level. Today a rewind that keeps counting gets called a long blip once it passes `L` (Pouarua-Farm-E,
   2026-01-21 11:41). Accept a return only when `|v − (L + E)| ≤ max(slack, 20% × E) + 1 kWh`, where `E`
   is the expected energy since `tL`. `E` comes from instantaneous power where it's clean, or else falls
   between 0 and `limit × Δt`, and the return must be within that range minus the rewind size.
   Otherwise the drop is a `rewind` (its values were seen before) or a `reset`.
3. **32-bit wrap.** A step of `k × 2³² / 10` (within the slack) is `invalid`. Seen on Bellevue-Farms,
   Christensen-Farms and NZGB-Hastings-2.
4. **Duplicates.** As in the earlier plan.

## Filling

A bad span of **one reading** is `deleted`: no row, and no estimate.

For a bad span of 2 or more readings, between good readings `(tA, A)` and `(tB, B)`:

1. **From instantaneous power**, when all of these hold:
   - the counter's `sync_baseline.kind` is `normal`;
   - instantaneous power covers at least 90% of the span;
   - the integrated energy `E(tA→tB)` is within 25% of `B − A`.

   Then `value(t) = A + (B − A) × E(tA→t) / E(tA→tB)`. The span keeps the real shape of production and
   still lands exactly on `B`. Flag `filled_inst`.
2. Otherwise, if the span lasts **1 hour or less**: linear interpolation, flag `interpolated`.
3. Otherwise: `gap`.

When `E(tA→tB)` is 0 (night), the fill is flat at `A`, which is correct.

This applies to bad spans: readings that exist but are wrong. Outages, where there are no readings,
are never filled.

## Stitching resets and rewinds

At a reset or rewind at reading `s`, with last good `(tL, L)`:

- `expected = L + E(tL→ts)`, from instantaneous power when clean, or else `L` (production during a short
  step is small).
- The offset becomes `expected − v_s`. Offsets add up, so `value = raw + Σ offsets`.
- A row goes in `counter_events` with `status = 'unreviewed'`. Until it's reviewed, the provisional
  offset counts.
- A jump that isn't explained by an outage (meter swap) gets a negative offset, and is reviewed the same
  way.
- Monotonic guard: the cleaned value is never written below the previous one. Hits are counted in `meta`.
  The target is 0.

## Review

A person reviews every stitch in the data debugger:
- The anomaly table lists `counter_events`, filterable by status.
- Each row has **Confirm** and **Reject** actions, and shows the raw and cleaned counter around it.
- **Confirm** keeps the stitch and its offset.
- **Reject** removes the stitch. The step is then treated as bad readings until the counter recovers,
  so it gets a gap rather than an offset.

Decisions are stored in a `counter_review(system_id, metric, start_ts, decision, reviewed_by,
reviewed_at)` table in the clean database. The server writes it, and every `clean` run reads it, so
decisions survive a rebuild. The cleaned table only changes on the next `clean` run, and the debugger
shows that a run is needed.

## Steps

1. **Detector changes** (Detection, items 1–4), with unit tests built from real slices:
   - Pouarua-Farm-E 2026-01-21 11:41: a rewind, stitched (not a long blip).
   - Pouarua-Farm-E 2026-01-22 11:30:56: a single-reading blip on solar and charge. All five counters
     are bad, through the whole-record rule.
   - Pouarua-Farm-E 2026-10-31 18:21 NZ: a stale blip, filled.
   - Mundtville-826 2026-03-13: 4 stale blips in an hour.
   - Bellevue-Farms 2026-10-15 16:30: a 32-bit wrap.
   - Rodger-Lamb 2026-09-16 16:05: a reset, stitched, with the offset from instantaneous power.
   - Pouarua-Farm-E export spikes, 2026-09-04: filled.
   - FLO-ETC100 duplicates: dropped.
2. **`clean` package and subcommand:** flags, filling, stitching, the monotonic guard, and the tables
   above. Process one system at a time, as precompute does.
3. **Run it over the archive and report:**
   - row counts and flag counts;
   - guard hits;
   - stitches and their offsets;
   - for each system and metric, the raw against the cleaned total;
   - cleaned daily energy against integrated instantaneous energy for each day: how many days agree
     within 5%, before and after cleaning.
4. **Debugger:** a "cleaned" line in both views, with flags as marks. Add the `counter_events` review
   list to the anomaly table, with Confirm and Reject (see Review).
5. **Hand-off:** document the tables for the data-model work, and port the same rules to ingest.

## Status (2026-12-10)

Built: `make debugger-clean` (about 4 minutes, 3.9 GB peak) writes `sunvolt-2026-12-08-clean.duckdb`, and the
debugger shows the cleaned line and the stitch review list with Confirm, Reject and Undo.

First run:
- `counter_clean`: 62.0M rows over 74 systems. No duplicate keys, and no falls.
- Flags: ok 61.94M, gap 4.77M (4.73M of them zeros from counters that stopped being reported), commissioning
  601k, duplicate 75k, filled_inst 62k, deleted 6.5k, interpolated 5.9k.
- 365 stitches, all unreviewed: 179 resets (median offset 233 kWh), 95 rewinds (median 3.9 kWh) and 91
  jumps (median 850 kWh).
- 85 monotonic guard hits, 82 of them on CB-Farms solar, each at most 0.3 kWh.
- Days where the counter agrees with integrated instantaneous energy within 5%: 84.28% raw, 84.38%
  cleaned. Days that are way off: 567 raw, 518 cleaned. Most of the rest are the out-of-sync scope
  differences, which cleaning doesn't change.

Changes from the plan, made while building:
- **No primary key on `counter_clean`.** Indexing 62M rows is costly. Uniqueness is enforced while writing,
  and checked.
- **Duplicates** are out-of-order records: within 60 s of the last kept reading, with no counter newer and
  at least one older. "Half a polling interval" broke when polling changed (113k false duplicates on
  Aspara-Pacific).
- **Returns:** within 1 h, a return must land on the last value plus instantaneous energy, within the
  tolerance. Later, it must also be a sudden step back of at least half the fault.
- **Overflow:** any value at or above 2³²/20 is `invalid` (`wrap32`), as is a step of a whole number of
  wraps.
- **Resolution** estimates ignore steps over 5 kWh and are capped at 1 kWh (Baron-Farm's export flip-flops
  had inflated its slack).
- **A counter is used** when at least 10% of its readings are valid. Zero or missing runs of an hour or
  more don't trigger the whole-record rule; they had cascaded into millions of gaps on units that stopped
  reporting grid counters.
- **Stale snapshots** match on the solar/charge/discharge triple, since import and export keep counting.
- **A removed reading's flag is the outcome** (`deleted`, `filled_inst`, `interpolated` or `gap`), not the
  reason. The reason is in the debugger's anomaly table: new classes `stale`, `rewind` and `wrap32`.
- Two of the plan's examples turned out different: Rodger-Lamb 2026-09-16 is a two-reading blip of foreign
  values during commissioning, and the duplicates are on FLO (a site total), not FLO-ETC100.

Next: review the 365 stitches in the debugger's "All stitches" tab, which lists every system's and sorts the
largest offsets first (AgVance-TeAwamutu import +53,359 kWh, Neer-ChesterRd export +41,655 kWh), then rerun
`make debugger-clean`.

## Open questions

1. **Site totals:** if consumers need them later, rebuild them by summing the cleaned units.
2. **Upstream:** ask Sunvolt why the stream sends stale snapshots (Pouarua-Farm-E, Oct–Nov 2026).

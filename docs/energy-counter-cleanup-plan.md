# Energy counter cleanup: plan

Goal: a cleaned lifetime counter for each system and field, produced at ingest, that never shows a
blip, a sentinel or a step backwards. Raw readings are kept unchanged, so the cleaned series can be
rebuilt whenever the rules change.

The anomalies this handles are described in
[energy-counter-anomalies-plan.md](energy-counter-anomalies-plan.md), the
[fleet report](https://claude.ai/artifact/SwncGGh7J5MFnHguk2jMNH) and the
[bcedge report](https://claude.ai/artifact/6Bo3Ztj7qWTFK3rwiKvHW5).

## Decisions

- **Where:** at ingest. Raw readings are stored as they are. A cleaned series is written beside them,
  with a flag on each reading. A rebuild from raw gives the same result.
- **Consumers:** lifetime totals only. The cleaned value must be monotonic and close to the truth.
  The energy split within an interval doesn't matter.
- **Resets:** stitched with an offset so the cleaned counter carries on from the last good value.
  A person confirms each one.
- **Long gaps:** left as gaps. No values are invented for spans over 1 hour.

## What the data says

Sunvolt systems that have both sources (68 of them), from 2026-06-01 to 2026-12-08. API records run up
to 2026-10-22, and Kinesis stream records after that.

| | API | Stream |
|---|---|---|
| System-days | 6,503 | 3,029 |
| Rate blips | 1,674 | 223 |
| Rate blips back within 1 h | 1,469 (88%) | 188 (84%) |
| Rate blips taking more than 24 h to return | 63 | 10 |
| Zero/max runs | 1,270 | 1,707 |
| Zero/max runs of 1 h or less | 1,187 (93%) | 1,684 (99%) |
| Median blip size | 2,167 kWh | 2 kWh |

The blips differ by source:

- **API:** values that are wrong, not stale. Site totals drop to half (Kaiwaiwai-Farms, NZGB-Hastings,
  Gavins-Goats). Other values fall to under 0.4× or jump to over 2.4× (Drumpeel-Farm, CB-Farms), or
  are fixed bogus values (Pouarua-Farm-E export in September: 22091.9 four times on 2026-09-04).
  The ingestor already drops the 64-bit max values (1.8e17+).
- **Stream:**
  - **Stale snapshots:** every counter goes back to an earlier real reading together. On Pouarua-Farm-E
    on 2026-10-31 at 05:21 UTC, 3 readings repeat the values from 2026-10-30 17:30 UTC.
  - **Out-of-order records:** FLO sends about 4 records per 30 s, and some carry the previous value.
  - **Zero runs:** mostly Pouarua-Farm-D and Pouarua-Farm-E.
- **bcedge:** the uint32 max sentinel (429,496,729,500) at inverter wake and sleep, and once at a
  restart. There was one reset (Craig export, 2026-11-12) and zeros during commissioning. There were
  no blips.

## Deleted, interpolated or left as a gap

Each reading's counter value gets exactly one flag. The cleaned value comes from the flag.

| Flag | Applies to | Cleaned value |
|---|---|---|
| `ok` | A plausible value: no fall, and the rise is within the rate limit | raw + offset |
| `duplicate` | An extra record: less than half a polling interval after a good reading, with no counter newer than it (FLO) | **deleted**: the whole record is left out of the cleaned series |
| `invalid` | 0 after the counter has first counted, negative, ≥ 1.8e17, or the uint32 sentinel × scale | **deleted** value, then interpolated or left as a gap by span (below) |
| `blip` | Implausible against the last good value, and back to plausible within the lookahead | **deleted** value, then interpolated or left as a gap by span (below) |
| `interpolated` | An `invalid` or `blip` value where the bad span lasts **1 h or less** and has good values either side | linear between the good values either side |
| `gap` | An `invalid` or `blip` value where the bad span lasts **more than 1 h** | null |
| `pending` | Implausible, and the lookahead isn't over yet | null for now; the total shows the last good value |
| `reset` / `jump` | No return within 24 h | stitched by an offset (see Resets and jumps) |
| `commissioning` | Before the counter first counts, or before a configured start date | null |

**Whole-record rule.** When 2 or more counters on one reading are `invalid` or `blip`, all five
counters on that reading are treated as bad. This covers whole Modbus blocks failing (PV, charge
and discharge zero together), stale snapshots, and API records with `CurrentMode = Stopped` and zero
phases. A counter that happens to fall within the slack would otherwise get through.

**Interpolation.** For good values `(tA, A)` and `(tB, B)` either side, a bad reading at `t` gets
`A + (B − A) × (t − tA) / (tB − tA)`. The result is monotonic, because `B ≥ A` is required before a
span is accepted as a blip.

## Detection

These are the existing rules in `tools/counter-anomalies/detect.js`, run incrementally:

1. Mark `invalid` values. Compute `L`, the last trusted value, and `tL`, when it first appeared.
2. A value is plausible when `L − slack ≤ v ≤ L + limit × max(t − tL, 5 min) + slack`.
   - The slack is the larger of 0.25 kWh and the counter's resolution.
   - The limit comes from config for each system: the rated kW (100 or 200), PV × 1.44, and × 2 for
     site totals.
3. An implausible value goes into `pending` and starts a bad span. Later readings join the span
   until one is plausible from `L` and moves back from the bad value. That closes the span as a blip.
4. When the span closes within 1 h, its readings are `interpolated`. Otherwise they are `gap`.
5. When no return comes within 24 h, the span becomes a reset (if it fell) or a jump (if it rose).
   A jump is accepted without review when the energy fits the gap before it: `dv ≤ limit × gap`.
   That is catch-up after an outage, not a fault.
6. Three or more jumps less than an hour apart are a sustained run: real output. It is accepted, and
   it raises a review item to check the system's rated kW.

**Ingest latency.** The cleaned value lags only while a span is pending. The total holds at `L` for up
to 1 h for a blip, or up to 24 h before a reset is decided. The 63 API blips and 10 stream blips that
took more than 24 h to return will first look like resets. When the counter later returns to the old
level, the rebuild turns the reset back into a long blip with `gap` readings, and no review is needed.

## Resets and jumps

- When a reset is detected, a provisional offset `L − v` is applied, so the cleaned counter carries on
  from `L`. The event is written as `pending_review`.
- A reviewer confirms it, rejects it (it's treated as a blip or gap instead), or edits the offset.
  The decision is stored as data, and the rebuild reads it.
- An unexplained jump (for example, a meter swap to a unit with a higher starting value) is handled
  the same way, with a negative offset. It is accepted by default until it's reviewed.
- Offsets add up over time. The cleaned value is `raw + Σ offsets`.
- As a last guard, the cleaned value is never written below the previous cleaned value. Each time
  this guard is hit, it is counted, because it means a rule has missed something.

## Storage

| Table | Contents |
|---|---|
| `inverter_data`, `bcedge_telemetry` | raw, unchanged |
| `counter_clean` | `system, field, time, raw, value, flag, offset`: one row per reading and counter, with `value` null for `gap`, `pending` and `commissioning`, and `duplicate` rows left out |
| `counter_events` | `system, field, class, start, end, readings, magnitude_kwh, offset, status, reviewed_by, reviewed_at` |
| `counter_state` | for each system and field: `L`, `tL`, the offset, and the open span (its readings), so ingest can resume |
| `counter_config` | for each system: rated kW, site-total scale, resolution override, commissioning end, fields to hide, the sentinel(s) for the edge type |

A rebuild for one system, from a given time, works like this:
- It deletes `counter_clean` rows from that time onward.
- It replays the raw rows through the same code, from the `counter_state` taken at the start.
- Review decisions in `counter_events` are inputs to the replay, so it keeps them.

## Per-source config to start with

| Source | Setting |
|---|---|
| Sunvolt API (history) | Invalid values are 0 and ≥ 1.8e17. Site totals: Kaiwaiwai-Farms, Martinborough-P-and-K, NZGB-Hastings, Trinity Holdings Ltd and VN_KM-Thomas are × 2. Gavins-Goats is rated at 200 kW. |
| Sunvolt stream | As for the API, plus the `duplicate` rule. Polling is read from the data (30, 60 or 300 s). |
| bcedge | The invalid value is 4294967295 × the field's scale (× 100 for PV, charge and discharge; × 10 for import and export). Rumball Battery's PV is hidden. Craig's commissioning ends at 2026-11-12 14:05 NZDT. Its export reset on that date needs review. |

## Steps

1. **Prototype in JavaScript** in `tools/counter-anomalies/`.
   - Add `clean.js` on top of `detect.js`. It takes raw readings, config and review decisions, and
     returns the cleaned rows and events.
   - It must give the same result whether it's fed all the data at once or in chunks.
2. **Regression cases from real data.** Each case is a short slice of raw readings, with the
   expected flags and cleaned values:
   - Pouarua-Farm-E stale snapshot (2026-10-31 05:21 UTC): 3 readings `interpolated`.
   - FLO out-of-order records (2026-11-27 20:54–21:03 UTC): extra records `duplicate`, and the
     counter monotonic.
   - Pouarua-Farm-E export spikes (2026-09-04): `interpolated`.
   - A Kaiwaiwai-Farms half-value dip: `interpolated`.
   - A long blip of 1–24 h: `gap`.
   - A blip that returns after 3 days: a provisional reset, reverted.
   - Craig export reset (2026-11-12): `reset`, offset 14.45 kWh, `pending_review`.
   - Rumball PV sentinels at dawn and dusk: `invalid`, then `interpolated` or `gap` depending on the gap.
3. **Run it over the whole archive** (Sunvolt 2026-12-08 and bcedge). Report:
   - the flag counts, by source;
   - how many times the monotonic guard was hit (target: 0);
   - the reset and jump review queue;
   - each system's final cleaned total against its raw total.
4. **Review page:** the queue from step 3, with the raw and cleaned counter around each event, so a
   person can confirm or reject it. This could be a version of the fleet report.
5. **Port the cleaner into the ingest path** of the new data model. Keep `counter_state` so each new
   reading is handled in constant time.

## Open questions

1. **Site totals in the API history.** Should a site total be rebuilt from its ‑1/‑2 units where they
   exist, rather than interpolating the half-value dips? That gives real values, not estimates.
2. **Who reviews resets, and how quickly?** Until someone reviews it, a provisional offset counts in
   the totals.
3. **Fixes upstream.** Ask Sunvolt why the stream resends old snapshots and out-of-order records.
   Ask whether bcedge can publish null instead of the uint32 sentinel.
4. **How far back to rebuild.** All history, or from the start of the stream (2026-10-22)?
